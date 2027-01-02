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

func conflictCard(uid, name string) []byte {
	return []byte("BEGIN:VCARD\r\nVERSION:4.0\r\nUID:" + uid + "\r\nFN:" + name + "\r\nEND:VCARD\r\n")
}

func conflictCardWithEmail(uid, name, email string) []byte {
	return []byte("BEGIN:VCARD\r\nVERSION:4.0\r\nUID:" + uid + "\r\nFN:" + name +
		"\r\nEMAIL:" + email + "\r\nEND:VCARD\r\n")
}

func escapedCardData(body []byte) string {
	value := strings.ReplaceAll(string(body), "&", "&amp;")
	value = strings.ReplaceAll(value, "<", "&lt;")
	return strings.ReplaceAll(value, ">", "&gt;")
}

func TestPullConflictBlocksOnlyMappingAndAdvancesBookFence(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	require := require.New(t)

	var mu sync.Mutex
	cards := map[string]struct {
		body []byte
		etag string
	}{
		"alice": {body: conflictCard("alice", "Alice Base"), etag: `"alice-1"`},
		"bob":   {body: conflictCard("bob", "Bob Base"), etag: `"bob-1"`},
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		var events strings.Builder
		for _, uid := range []string{"alice", "bob"} {
			card := cards[uid]
			events.WriteString(cardResponseRaw("/books/personal/"+uid+".vcf", card.etag, escapedCardData(card.body)))
		}
		writeDAVXML(t, w, syncResponse(events.String(), ""))
	}))
	t.Cleanup(server.Close)
	service, st, book := newPullService(t, server, false)

	_, err := service.Sync(t.Context(), SyncOptions{Full: true})
	require.NoError(err)
	books, err := carddavrepo.New(st.Core()).ListAddressBooks(t.Context(), carddavrecord.AllAccounts)
	require.NoError(err)
	beforeRevision := books[0].SyncRevision
	alice, err := carddavrepo.New(st.Core()).GetResource(t.Context(), book.ID, server.URL+"/books/personal/alice.vcf")
	require.NoError(err)
	require.NotNil(alice.PersonID)
	bob, err := carddavrepo.New(st.Core()).GetResource(t.Context(), book.ID, server.URL+"/books/personal/bob.vcf")
	require.NoError(err)
	_, err = st.AddPersonContactPointContext(t.Context(), *alice.PersonID, store.PersonContactPointInput{
		AddressKind: store.ContactAddressEmail, OriginalValue: "alice-local@example.test",
		Envelope: store.ValueEnvelopeInput{Source: store.ProvenanceUser},
	})
	require.NoError(err)

	mu.Lock()
	cards["alice"] = struct {
		body []byte
		etag string
	}{body: conflictCard("alice", "Alice Remote"), etag: `"alice-2"`}
	cards["bob"] = struct {
		body []byte
		etag string
	}{body: conflictCard("bob", "Bob Remote"), etag: `"bob-2"`}
	mu.Unlock()

	_, err = service.Sync(t.Context(), SyncOptions{Full: true})
	require.NoError(err)
	books, err = carddavrepo.New(st.Core()).ListAddressBooks(t.Context(), carddavrecord.AllAccounts)
	require.NoError(err)
	assert.Equal(beforeRevision+1, books[0].SyncRevision)

	afterAlice, err := carddavrepo.New(st.Core()).GetResource(t.Context(), book.ID, alice.Href)
	require.NoError(err)
	assert.Equal(alice.RemoteBody, afterAlice.RemoteBody, "conflicted mapping must retain its last common remote state")
	afterBob, err := carddavrepo.New(st.Core()).GetResource(t.Context(), book.ID, bob.Href)
	require.NoError(err)
	assert.Equal(cards["bob"].body, afterBob.RemoteBody, "unrelated mapping must continue applying")

	conflicts, err := service.ListConflicts(t.Context())
	require.NoError(err)
	require.Len(conflicts, 1)
	assert.Equal(alice.Href, conflicts[0].Href)
	assert.Contains(string(conflicts[0].LocalBody), "EMAIL:alice-local@example.test")
	assert.Equal(cards["alice"].body, conflicts[0].RemoteBody)

	views, err := service.ListConflictViews(t.Context())
	require.NoError(err)
	require.Len(views, 1)
	assert.Equal(book.ID, views[0].AddressBook.ID)
	assert.NotContains(views[0].AddressBook.Name, "http")
	assert.Equal(ConflictSidePresent, views[0].LocalState)
	assert.Equal(ConflictSidePresent, views[0].RemoteState)
	assert.Equal([]ResolutionChoice{ResolutionKeepLocal, ResolutionKeepRemote}, views[0].AllowedResolutions)

	detail, err := service.GetConflictView(t.Context(), conflicts[0].ID)
	require.NoError(err)
	assert.Equal(ConflictSidePresent, detail.Base.State)
	assert.Equal("Alice Base", detail.Base.DisplayName)
	assert.Equal("Alice Remote", detail.Remote.DisplayName)
	assert.Contains(detail.Local.Emails, "alice-local@example.test")
}

func TestSyncKeepsGoingPastAContactThatCannotBeCompared(t *testing.T) {
	t.Parallel()
	for _, removed := range []bool{false, true} {
		t.Run(fmt.Sprintf("removed=%t", removed), func(t *testing.T) {
			t.Parallel()
			assert, require := assert.New(t), require.New(t)
			// This location has no vCard 4 spelling, so the contact cannot be rendered.
			alice := "BEGIN:VCARD\r\nVERSION:3.0\r\nUID:alice\r\nFN:Alice\r\nGEO:somewhere\r\n%sEND:VCARD\r\n"
			round := 1
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				if round == 1 {
					writeDAVXML(t, w, syncResponse(cardResponseRaw("/books/personal/alice.vcf", `"1"`, fmt.Sprintf(alice, ""))+
						cardResponseRaw("/books/personal/bob.vcf", `"1"`, escapedCardData(conflictCard("bob", "Bob"))), ""))
					return
				}
				events := cardResponseRaw("/books/personal/bob.vcf", `"2"`, escapedCardData(conflictCard("bob", "Bob New")))
				if !removed {
					events += cardResponseRaw("/books/personal/alice.vcf", `"2"`, fmt.Sprintf(alice, "TITLE:Engineer\r\n"))
				}
				writeDAVXML(t, w, syncResponse(events, ""))
			}))
			t.Cleanup(server.Close)
			service, st, book := newPullService(t, server, false)
			_, err := service.Sync(t.Context(), SyncOptions{Full: true})
			require.NoError(err)
			before, err := carddavrepo.New(st.Core()).GetResource(t.Context(), book.ID, server.URL+"/books/personal/alice.vcf")
			require.NoError(err)
			_, err = st.AddPersonContactPointContext(t.Context(), *before.PersonID, store.PersonContactPointInput{
				AddressKind: store.ContactAddressEmail, OriginalValue: "alice-local@example.test",
				Envelope: store.ValueEnvelopeInput{Source: store.ProvenanceUser},
			})
			require.NoError(err)

			round = 2
			_, err = service.Sync(t.Context(), SyncOptions{Full: true})
			require.NoError(err)
			after, err := carddavrepo.New(st.Core()).GetResource(t.Context(), book.ID, before.Href)
			require.NoError(err)
			assert.Equal(before.RemoteBody, after.RemoteBody)
			assert.Equal(before.PersonID, after.PersonID)
			bob, err := carddavrepo.New(st.Core()).GetResource(t.Context(), book.ID, server.URL+"/books/personal/bob.vcf")
			require.NoError(err)
			assert.Equal(`"2"`, bob.RemoteETag)
		})
	}
}

func TestPullConflictCapturesLocalEditAgainstRemoteDelete(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	require := require.New(t)

	var mu sync.Mutex
	deleted := false
	body := conflictCard("alice", "Alice Base")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if r.Method == http.MethodGet {
			if deleted {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			w.Header().Set("ETag", `"one"`)
			_, err := w.Write(body)
			assert.NoError(err)
			return
		}
		events := ""
		if !deleted {
			events = cardResponseRaw("/books/personal/alice.vcf", `"one"`, escapedCardData(body))
		}
		writeDAVXML(t, w, syncResponse(events, ""))
	}))
	t.Cleanup(server.Close)
	service, st, book := newPullService(t, server, false)
	_, err := service.Sync(t.Context(), SyncOptions{Full: true})
	require.NoError(err)
	mapping, err := carddavrepo.New(st.Core()).GetResource(t.Context(), book.ID, server.URL+"/books/personal/alice.vcf")
	require.NoError(err)
	require.NotNil(mapping.PersonID)
	_, err = st.DB().Exec(st.Rebind(`INSERT INTO carddav_publications
		(person_id, desired, address_book_id, href) VALUES (?, TRUE, ?, ?)`),
		*mapping.PersonID, book.ID, mapping.Href)
	require.NoError(err)
	_, err = st.AddPersonContactPointContext(t.Context(), *mapping.PersonID, store.PersonContactPointInput{
		AddressKind: store.ContactAddressEmail, OriginalValue: "alice-local@example.test",
		Envelope: store.ValueEnvelopeInput{Source: store.ProvenanceUser},
	})
	require.NoError(err)
	mu.Lock()
	deleted = true
	mu.Unlock()

	_, err = service.Sync(t.Context(), SyncOptions{Full: true})
	require.NoError(err)
	conflicts, err := service.ListConflicts(t.Context())
	require.NoError(err)
	require.Len(conflicts, 1)
	assert.True(conflicts[0].RemoteTombstone)
	assert.False(conflicts[0].LocalTombstone)
	_, err = carddavrepo.New(st.Core()).GetResource(t.Context(), book.ID, mapping.Href)
	require.NoError(err, "conflict must retain the mapping")
	require.NoError(service.ResolveConflict(t.Context(), conflicts[0].ID, ResolutionKeepRemote))
	_, err = carddavrepo.New(st.Core()).GetResource(t.Context(), book.ID, mapping.Href)
	require.ErrorIs(err, carddavrecord.ErrResourceNotFound)
	_, err = carddavrepo.New(st.Core()).GetPublication(t.Context(), *mapping.PersonID)
	require.ErrorIs(err, carddavrecord.ErrPublicationNotFound)
}

func TestResolveEditedContactReplacedByGroup(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	require := require.New(t)

	fixture, service, st, personID := publishedImportFixture(t)
	person, err := st.GetPersonContext(t.Context(), personID)
	require.NoError(err)
	_, err = st.UpdatePersonDisplayNameContext(t.Context(), personID, person.Revision, new("Alice Local"))
	require.NoError(err)

	group := []byte("BEGIN:VCARD\r\nVERSION:4.0\r\nUID:family\r\nFN:Family\r\nKIND:group\r\nEND:VCARD\r\n")
	puts := fixture.puts
	fixture.setRemote(group, `"group"`)
	_, err = service.Sync(t.Context(), SyncOptions{Full: true})
	require.NoError(err)
	conflicts, err := service.ListConflicts(t.Context())
	require.NoError(err)
	require.Len(conflicts, 1)
	conflict := conflicts[0]
	require.True(conflict.RemoteTombstone)

	// Keeping the local version must not overwrite the group. The same
	// reviewed conflict can still be resolved by accepting contact absence.
	require.ErrorIs(service.ResolveConflict(t.Context(), conflict.ID, ResolutionKeepLocal), ErrGroupCard)
	mapping, err := carddavrepo.New(st.Core()).GetResource(t.Context(), conflict.AddressBookID, conflict.Href)
	require.NoError(err)
	assert.Equal(conflict.BaseRemoteETag, mapping.RemoteETag)
	require.NoError(service.ResolveConflictAtRevision(t.Context(), conflict.ID, ResolutionKeepRemote, &conflict.ReviewRevision))

	_, err = carddavrepo.New(st.Core()).GetResource(t.Context(), conflict.AddressBookID, conflict.Href)
	require.ErrorIs(err, carddavrecord.ErrResourceNotFound)
	_, err = carddavrepo.New(st.Core()).GetPublication(t.Context(), personID)
	require.ErrorIs(err, carddavrecord.ErrPublicationNotFound)
	person, err = st.GetPersonContext(t.Context(), personID)
	require.NoError(err)
	assert.Equal(new("Alice Local"), person.DisplayName)
	require.NoError(service.ReconcilePublications(t.Context()))
	assert.Equal(puts, fixture.puts)
	assert.Zero(fixture.deletes)
	assert.Equal(group, fixture.body)
}

func TestSyncRecoversConflictMutationReplacedByGroup(t *testing.T) {
	for _, rollbackFails := range []bool{false, true} {
		t.Run(fmt.Sprintf("rollbackFails=%t", rollbackFails), func(t *testing.T) {
			fixture := &mutationFixture{body: conflictCard("person", "Remote base"), etag: `"base"`}
			handler := fixture.handler(t)
			reports := 0
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == "REPORT" {
					reports++
					writeDAVXML(t, w, syncResponse(cardResponseRaw("/books/personal/bob.vcf", `"bob"`, string(conflictCard("bob", "Bob"))), ""))
					return
				}
				handler(w, r)
			}))
			t.Cleanup(server.Close)
			service, st, book := newPullService(t, server, false)
			var personID int64
			err := st.DB().QueryRowContext(t.Context(), st.Rebind(`INSERT INTO persons (vcard_uid, display_name) VALUES (?, ?) RETURNING id`), "person", "Alice").Scan(&personID)
			require.NoError(t, err)
			base := fixture.body
			hash, err := SemanticHash(base)
			require.NoError(t, err)
			account, err := carddavrepo.New(st.Core()).GetAccountByID(t.Context(), carddavrecord.DefaultAccountID)
			require.NoError(t, err)
			_, err = st.ApplyCardDAVSyncPlanContext(t.Context(), carddavrecord.SyncPlan{
				AddressBookID: book.ID, ConnectionGeneration: account.ConnectionGeneration, SyncRevision: book.SyncRevision,
				Upserts: []carddavrecord.RemoteResource{{Href: book.CanonicalURL + "person.vcf", RemoteUID: "person", RemoteETag: `"base"`, RemoteBody: base, SemanticHash: hash}},
			})
			require.NoError(t, err)
			require.NoError(t, st.SetCardDAVBookRolesContext(t.Context(), book.ID, store.CardDAVBookRoles{IsSubscribed: true}, nil))
			_, err = st.AddPersonContactPointContext(t.Context(), personID, store.PersonContactPointInput{
				AddressKind: store.ContactAddressEmail, OriginalValue: "alice@example.test",
				Envelope: store.ValueEnvelopeInput{Source: store.ProvenanceUser},
			})
			require.NoError(t, err)
			mapping, err := carddavrepo.New(st.Core()).GetResourceForPerson(t.Context(), book.ID, personID)
			require.NoError(t, err)
			books, err := carddavrepo.New(st.Core()).ListAddressBooks(t.Context(), carddavrecord.AllAccounts)
			require.NoError(t, err)
			remoteBody := conflictCard("person", "Remote update")
			remoteHash, err := SemanticHash(remoteBody)
			require.NoError(t, err)
			remote := carddavrecord.RemoteResource{Href: mapping.Href, RemoteUID: "person", RemoteETag: `"remote"`, RemoteBody: remoteBody, SemanticHash: remoteHash}
			capture, needed, err := service.prepareMappingConflict(t.Context(), books[0], *mapping, &remote, false)
			require.NoError(t, err)
			require.True(t, needed)
			conflict, err := st.RecordCardDAVConflictContext(t.Context(), capture)
			require.NoError(t, err)
			localHash, err := SemanticHash(conflict.LocalBody)
			require.NoError(t, err)
			pending, err := st.PrepareCardDAVConflictLocalContext(t.Context(), store.CardDAVConflictLocalPlan{
				ConflictID: conflict.ID, ExpectedMappingRevision: conflict.MappingRevision,
				RemoteETag: conflict.RemoteETag, OutgoingSemanticHash: localHash,
			})
			require.NoError(t, err)
			require.True(t, pending.ConflictOwned)
			fixture.setRemote([]byte("BEGIN:VCARD\r\nVERSION:4.0\r\nUID:family\r\nFN:Family\r\nKIND:group\r\nEND:VCARD\r\n"), `"group"`)
			if rollbackFails {
				query := `CREATE TRIGGER reject_conflict_rollback BEFORE UPDATE OF local_mutation_intent ON carddav_conflicts BEGIN SELECT RAISE(FAIL, 'rollback rejected'); END`
				if st.IsPostgreSQL() {
					_, err = st.DB().ExecContext(t.Context(), `CREATE FUNCTION reject_conflict_rollback() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'rollback rejected'; END $$`)
					require.NoError(t, err)
					query = `CREATE TRIGGER reject_conflict_rollback BEFORE UPDATE OF local_mutation_intent ON carddav_conflicts FOR EACH ROW EXECUTE FUNCTION reject_conflict_rollback()`
				}
				_, err = st.DB().ExecContext(t.Context(), query)
				require.NoError(t, err)
			}
			result, err := service.Sync(t.Context(), SyncOptions{Full: true})
			if rollbackFails {
				var syncErr *cardDAVSyncError
				require.ErrorAs(t, err, &syncErr)
				require.ErrorContains(t, syncErr.Unwrap(), "rollback rejected")
				assert.Zero(t, reports)
			} else {
				require.NoError(t, err)
				assert.Equal(t, 1, result.Created)
				bob, err := carddavrepo.New(st.Core()).GetResource(t.Context(), book.ID, server.URL+"/books/personal/bob.vcf")
				require.NoError(t, err)
				assert.NotNil(t, bob.PersonID)
			}
			conflict, err = carddavrepo.New(st.Core()).GetConflict(t.Context(), conflict.ID)
			require.NoError(t, err)
			if rollbackFails {
				assert.NotEmpty(t, conflict.LocalMutationIntent)
			} else {
				assert.Empty(t, conflict.LocalMutationIntent)
			}
			assert.Zero(t, fixture.puts)
		})
	}
}

func TestPullConflictCapturesLocalDeleteAgainstRemoteEdit(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	require := require.New(t)

	var mu sync.Mutex
	body := conflictCard("alice", "Alice Base")
	etag := `"one"`
	remoteDeleted := false
	deletes := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		switch r.Method {
		case "REPORT":
			events := ""
			if !remoteDeleted {
				events = cardResponseRaw("/books/personal/alice.vcf", etag, escapedCardData(body))
			}
			writeDAVXML(t, w, syncResponse(events, ""))
		case http.MethodGet:
			if remoteDeleted {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			w.Header().Set("ETag", etag)
			_, err := w.Write(body)
			assert.NoError(err)
		case http.MethodDelete:
			deletes++
			assert.Equal(etag, r.Header.Get("If-Match"))
			remoteDeleted = true
			w.WriteHeader(http.StatusNoContent)
		default:
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
	}))
	t.Cleanup(server.Close)
	service, st, book := newPullService(t, server, false)
	_, err := service.Sync(t.Context(), SyncOptions{Full: true})
	require.NoError(err)
	mapping, err := carddavrepo.New(st.Core()).GetResource(t.Context(), book.ID, server.URL+"/books/personal/alice.vcf")
	require.NoError(err)
	require.NotNil(mapping.PersonID)
	person, err := st.GetPersonContext(t.Context(), *mapping.PersonID)
	require.NoError(err)
	require.NoError(st.DeletePersonContext(t.Context(), person.ID, person.Revision))
	mu.Lock()
	body = conflictCard("alice", "Alice Remote")
	etag = `"two"`
	mu.Unlock()

	_, err = service.Sync(t.Context(), SyncOptions{Full: true})
	require.NoError(err)
	conflicts, err := service.ListConflicts(t.Context())
	require.NoError(err)
	require.Len(conflicts, 1)
	assert.True(conflicts[0].LocalTombstone)
	assert.False(conflicts[0].RemoteTombstone)
	assert.Equal(body, conflicts[0].RemoteBody)
	require.NoError(service.ResolveConflict(t.Context(), conflicts[0].ID, ResolutionKeepLocal))
	assert.Equal(1, deletes)
	_, err = carddavrepo.New(st.Core()).GetResource(t.Context(), book.ID, mapping.Href)
	require.ErrorIs(err, carddavrecord.ErrResourceNotFound)
}

func TestPullAppliesEquivalentConcurrentOutcomesWithoutConflict(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	require := require.New(t)

	var mu sync.Mutex
	body := conflictCard("alice", "Alice Base")
	etag := `"one"`
	deleted := false
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if r.Method != "REPORT" {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		responses := ""
		if !deleted {
			responses = cardResponseRaw("/books/personal/alice.vcf", etag, escapedCardData(body))
		}
		writeDAVXML(t, w, syncResponse(responses, ""))
	}))
	t.Cleanup(server.Close)
	service, st, book := newPullService(t, server, false)
	_, err := service.Sync(t.Context(), SyncOptions{Full: true})
	require.NoError(err)
	mapping, err := carddavrepo.New(st.Core()).GetResource(t.Context(), book.ID, server.URL+"/books/personal/alice.vcf")
	require.NoError(err)
	require.NotNil(mapping.PersonID)
	personID := *mapping.PersonID
	_, err = st.AddPersonContactPointContext(t.Context(), personID, store.PersonContactPointInput{
		AddressKind: store.ContactAddressEmail, OriginalValue: "alice@example.test",
		Envelope: store.ValueEnvelopeInput{Source: store.ProvenanceUser},
	})
	require.NoError(err)
	snapshot, err := st.LoadCardDAVPersonSnapshotContext(t.Context(), personID, book.ID, mapping.Href)
	require.NoError(err)
	local, err := service.renderMappingEnvelope(t.Context(), snapshot, book, mapping)
	require.NoError(err)
	mu.Lock()
	body, etag = local.StoredBody, `"two"`
	mu.Unlock()

	_, err = service.Sync(t.Context(), SyncOptions{Full: true})
	require.NoError(err)
	conflicts, err := service.ListConflicts(t.Context())
	require.NoError(err)
	assert.Empty(conflicts)
	mapping, err = carddavrepo.New(st.Core()).GetResource(t.Context(), book.ID, mapping.Href)
	require.NoError(err)
	assert.Equal(`"two"`, mapping.RemoteETag)
	person, err := st.GetPersonContext(t.Context(), personID)
	require.NoError(err)
	require.NoError(st.DeletePersonContext(t.Context(), personID, person.Revision))
	mu.Lock()
	deleted = true
	mu.Unlock()

	_, err = service.Sync(t.Context(), SyncOptions{Full: true})
	require.NoError(err)
	conflicts, err = service.ListConflicts(t.Context())
	require.NoError(err)
	assert.Empty(conflicts)
	_, err = carddavrepo.New(st.Core()).GetResource(t.Context(), book.ID, mapping.Href)
	require.ErrorIs(err, carddavrecord.ErrResourceNotFound)
}

func TestKeepRemoteReimportsSubscribedCardAfterLocalDeleteWithoutPublicationReplay(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	require := require.New(t)

	fixture := &conflictMutationServer{}
	server := httptest.NewServer(fixture.handler(t))
	t.Cleanup(server.Close)
	service, st, personID, book := seededMutationServiceForServer(t, server)
	fixture.body = conflictCard("person", "Alice Base")
	fixture.etag = `"remote-base"`
	_, err := service.Sync(t.Context(), SyncOptions{Full: true})
	require.NoError(err)
	person, err := st.GetPersonContext(t.Context(), personID)
	require.NoError(err)
	require.NoError(st.DeletePersonContext(t.Context(), personID, person.Revision))
	latest := conflictCard("person", "Alice Retained")
	fixture.mu.Lock()
	fixture.body = latest
	fixture.etag = `"remote-retained"`
	fixture.mu.Unlock()

	_, err = service.Sync(t.Context(), SyncOptions{Full: true})
	require.NoError(err)
	conflicts, err := service.ListConflicts(t.Context())
	require.NoError(err)
	require.Len(conflicts, 1)
	require.NoError(service.ResolveConflict(t.Context(), conflicts[0].ID, ResolutionKeepRemote))
	mapping, err := carddavrepo.New(st.Core()).GetResource(t.Context(), book.ID, book.CanonicalURL+"person.vcf")
	require.NoError(err)
	require.NotNil(mapping.PersonID)
	assert.NotEqual(personID, *mapping.PersonID)
	assert.Equal(carddavrecord.GovernanceRemote, mapping.Governance)
	fixture.mu.Lock()
	requestsBeforeReconcile := fixture.puts + fixture.deletes + fixture.gets + fixture.reports
	fixture.mu.Unlock()
	require.NoError(service.ReconcilePublications(t.Context()))
	fixture.mu.Lock()
	assert.Equal(requestsBeforeReconcile, fixture.puts+fixture.deletes+fixture.gets+fixture.reports)
	fixture.mu.Unlock()
}

func TestKeepRemoteRebasesBoundImportedProjectionWithoutPublicationReplay(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	require := require.New(t)

	fixture := &conflictMutationServer{
		body: conflictCardWithEmail(
			"person", "Alice Remote Base", "alice.base@example.test",
		),
		etag: `"remote-1"`,
	}
	server := httptest.NewServer(fixture.handler(t))
	t.Cleanup(server.Close)
	service, st, book := newPullService(t, server, false)

	_, err := service.Sync(t.Context(), SyncOptions{Full: true})
	require.NoError(err)
	mapping, err := carddavrepo.New(st.Core()).GetResource(
		t.Context(), book.ID, book.CanonicalURL+"person.vcf",
	)
	require.NoError(err)
	require.NotNil(mapping.PersonID)
	personID := *mapping.PersonID
	person, err := st.GetPersonContext(t.Context(), personID)
	require.NoError(err)
	_, err = st.UpdatePersonDisplayNameContext(
		t.Context(), personID, person.Revision, new("Alice Local Label"),
	)
	require.NoError(err)
	_, err = st.AddPersonNameContext(t.Context(), personID, store.PersonNameInput{
		NameKind: store.PersonNameSort, SortAs: new("Local Sort Key"),
		OriginalValue: "Local Sort Key",
		Envelope:      store.ValueEnvelopeInput{Source: store.ProvenanceUser},
	})
	require.NoError(err)
	_, err = st.DB().Exec(st.Rebind(`INSERT INTO carddav_publications
		(person_id, desired, address_book_id, href) VALUES (?, TRUE, ?, ?)`),
		personID, book.ID, mapping.Href)
	require.NoError(err)

	retained := conflictCardWithEmail(
		"person", "Alice Remote Retained", "alice.retained@example.test",
	)
	fixture.mu.Lock()
	fixture.body = retained
	fixture.etag = `"remote-2"`
	fixture.mu.Unlock()
	_, err = service.Sync(t.Context(), SyncOptions{Full: true})
	require.NoError(err)
	conflicts, err := service.ListConflicts(t.Context())
	require.NoError(err)
	require.Len(conflicts, 1)

	require.NoError(service.ResolveConflict(
		t.Context(), conflicts[0].ID, ResolutionKeepRemote,
	))
	person, err = st.GetPersonContext(t.Context(), personID)
	require.NoError(err)
	require.NotNil(person.DisplayName)
	assert.Equal("Alice Local Label", *person.DisplayName,
		"an explicit local display label must not be overwritten")
	names, err := st.ListPersonNamesContext(t.Context(), personID, true)
	require.NoError(err)
	require.Len(names, 2)
	remoteName, userName := names[0], names[1]
	if remoteName.Envelope.Source == store.ProvenanceUser {
		remoteName, userName = userName, remoteName
	}
	require.NotNil(remoteName.Formatted)
	assert.Equal("Alice Remote Retained", *remoteName.Formatted)
	assert.Equal(store.ProvenanceCardDAVImport, remoteName.Envelope.Source)
	require.NotNil(userName.SortAs)
	assert.Equal("Local Sort Key", *userName.SortAs)
	assert.Equal(store.ProvenanceUser, userName.Envelope.Source)
	points, err := st.ListPersonContactPointsContext(t.Context(), personID, true)
	require.NoError(err)
	require.Len(points, 1)
	assert.Equal("alice.retained@example.test", points[0].OriginalValue)
	assert.Equal(store.ProvenanceCardDAVImport, points[0].Envelope.Source)

	mapping, err = carddavrepo.New(st.Core()).GetResource(t.Context(), book.ID, mapping.Href)
	require.NoError(err)
	snapshot, err := st.LoadPersonVCardSnapshotContext(t.Context(), personID)
	require.NoError(err)
	assert.Equal(snapshot.Fingerprint, mapping.LocalHash)
	publication, err := carddavrepo.New(st.Core()).GetPublication(t.Context(), personID)
	require.NoError(err)
	assert.True(publication.Desired)
	assert.Empty(publication.PendingOperation)

	fixture.mu.Lock()
	putsBefore, deletesBefore := fixture.puts, fixture.deletes
	getsBefore, reportsBefore := fixture.gets, fixture.reports
	fixture.mu.Unlock()
	require.NoError(service.ReconcilePublications(t.Context()))
	fixture.mu.Lock()
	assert.Equal(putsBefore, fixture.puts)
	assert.Equal(deletesBefore, fixture.deletes)
	assert.Equal(getsBefore, fixture.gets)
	assert.Equal(reportsBefore, fixture.reports)
	fixture.mu.Unlock()
}

func TestKeepRemoteRebasesImportedPersonCleanupBaseline(t *testing.T) {
	t.Parallel()
	removeFormattedName := func(t *testing.T, st *store.Store, personID int64) {
		t.Helper()
		names, err := st.ListPersonNamesContext(t.Context(), personID, true)
		require.NoError(t, err)
		require.Len(t, names, 1)
		require.NoError(t, st.SupersedePersonNameContext(t.Context(), personID, names[0].Envelope.ID, nil))
	}
	renameDisplay := func(t *testing.T, st *store.Store, personID int64) {
		t.Helper()
		person, err := st.GetPersonContext(t.Context(), personID)
		require.NoError(t, err)
		_, err = st.UpdatePersonDisplayNameContext(t.Context(), personID, person.Revision, new("Alice Local"))
		require.NoError(t, err)
	}
	tests := []struct {
		name                string
		makeLocalChange     func(t *testing.T, st *store.Store, personID int64)
		wantPersonRetained  bool
		publish             bool
		remoteName          string
		wantDisplayName     string
		malformedPreference bool
		followupName        bool
	}{
		{
			name: "discarded imported projection edit advances cleanup baseline",
			makeLocalChange: func(t *testing.T, st *store.Store, personID int64) {
				t.Helper()
				points, err := st.ListPersonContactPointsContext(t.Context(), personID, true)
				require.NoError(t, err)
				require.Len(t, points, 1)
				require.NoError(t, st.SupersedePersonContactPointContext(
					t.Context(), personID, points[0].Envelope.ID, nil,
				))
			},
		},
		{
			name:               "removed published formatted name is restored from unchanged remote name",
			publish:            true,
			remoteName:         "Alice Remote Base",
			makeLocalChange:    removeFormattedName,
			wantPersonRetained: true,
		},
		{
			name:    "removed published formatted name is restored from changed remote name",
			publish: true,
			makeLocalChange: func(t *testing.T, st *store.Store, personID int64) {
				t.Helper()
				renameDisplay(t, st, personID)
				removeFormattedName(t, st, personID)
			},
			wantPersonRetained: true,
			wantDisplayName:    "Alice Local",
			remoteName:         "Alice Local",
			followupName:       true,
		},
		{
			name:               "local display rename survives remote resolution and deletion",
			makeLocalChange:    renameDisplay,
			wantDisplayName:    "Alice Local",
			wantPersonRetained: true,
		},
		{
			name:                "unpublished malformed preference resolves while retaining local display rename",
			makeLocalChange:     renameDisplay,
			malformedPreference: true,
			remoteName:          "Alice Remote Base",
			wantDisplayName:     "Alice Local",
			wantPersonRetained:  true,
		},
		{
			name: "explicit user state keeps cleanup baseline",
			makeLocalChange: func(t *testing.T, st *store.Store, personID int64) {
				t.Helper()
				_, err := st.AddPersonNameContext(t.Context(), personID, store.PersonNameInput{
					NameKind: store.PersonNameSort, SortAs: new("User Sort Key"),
					OriginalValue: "User Sort Key",
					Envelope:      store.ValueEnvelopeInput{Source: store.ProvenanceUser},
				})
				require.NoError(t, err)
			},
			wantPersonRetained: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			assert := assert.New(t)
			require := require.New(t)

			fixture := &conflictMutationServer{
				body: conflictCardWithEmail(
					"person", "Alice Remote Base", "alice.base@example.test",
				),
				etag: `"remote-1"`,
			}
			server := httptest.NewServer(fixture.handler(t))
			t.Cleanup(server.Close)
			service, st, book := newPullService(t, server, false)

			_, err := service.Sync(t.Context(), SyncOptions{Full: true})
			require.NoError(err)
			mapping, err := carddavrepo.New(st.Core()).GetResource(
				t.Context(), book.ID, book.CanonicalURL+"person.vcf",
			)
			require.NoError(err)
			require.NotNil(mapping.PersonID)
			personID := *mapping.PersonID
			if tt.publish {
				require.NoError(service.PublishPerson(t.Context(), personID))
			}
			tt.makeLocalChange(t, st, personID)

			remoteName := tt.remoteName
			if remoteName == "" {
				remoteName = "Alice Remote Retained"
			}
			fixture.mu.Lock()
			fixture.body = conflictCardWithEmail(
				"person", remoteName, "alice.retained@example.test",
			)
			if tt.malformedPreference {
				fixture.body = bytes.Replace(fixture.body, []byte("EMAIL:"), []byte("EMAIL;PREF=abc:"), 1)
			}
			fixture.etag = `"remote-2"`
			fixture.mu.Unlock()
			_, err = service.Sync(t.Context(), SyncOptions{Full: true})
			require.NoError(err)
			conflicts, err := service.ListConflicts(t.Context())
			require.NoError(err)
			require.Len(conflicts, 1)
			require.NoError(service.ResolveConflict(
				t.Context(), conflicts[0].ID, ResolutionKeepRemote,
			))

			points, err := st.ListPersonContactPointsContext(t.Context(), personID, true)
			require.NoError(err)
			require.Len(points, 1)
			assert.Equal("alice.retained@example.test", points[0].OriginalValue)
			resolved, err := carddavrepo.New(st.Core()).GetConflict(t.Context(), conflicts[0].ID)
			require.NoError(err)
			assert.Equal(carddavrecord.ConflictResolved, resolved.Status)
			envelope, err := st.GetVCardResourceEnvelopeContext(t.Context(), fmt.Sprintf("carddav:%d", book.ID), mapping.Href)
			require.NoError(err)
			fnMappings := 0
			for _, native := range envelope.NativeMappings {
				if native.Identity.OriginalName == "FN" {
					fnMappings++
				}
			}
			assert.Equal(1, fnMappings)
			if tt.malformedPreference {
				assert.Equal(fixture.body, envelope.StoredBody)
				_, err = service.Sync(t.Context(), SyncOptions{Full: true})
				require.NoError(err)
				_, err = carddavrepo.New(st.Core()).GetPublication(t.Context(), personID)
				require.ErrorIs(err, carddavrecord.ErrPublicationNotFound)
				assert.Zero(fixture.puts)
			}
			if tt.followupName {
				fixture.mu.Lock()
				fixture.body = bytes.Replace(fixture.body, []byte("FN:"+remoteName), []byte("FN:Alice Final"), 1)
				fixture.etag = `"remote-3"`
				fixture.mu.Unlock()
				_, err = service.Sync(t.Context(), SyncOptions{Full: true})
				require.NoError(err)
				names, err := st.ListPersonNamesContext(t.Context(), personID, true)
				require.NoError(err)
				require.Len(names, 1)
				assert.Equal("Alice Final", names[0].OriginalValue)
			}

			fixture.mu.Lock()
			fixture.body = nil
			fixture.etag = ""
			fixture.mu.Unlock()
			_, err = service.Sync(t.Context(), SyncOptions{Full: true})
			require.NoError(err)
			_, err = carddavrepo.New(st.Core()).GetResource(t.Context(), book.ID, mapping.Href)
			require.ErrorIs(err, carddavrecord.ErrResourceNotFound)
			person, err := st.GetPersonContext(t.Context(), personID)
			if tt.wantPersonRetained {
				require.NoError(err)
				assert.Equal(personID, person.ID)
				if tt.wantDisplayName != "" {
					assert.Equal(new(tt.wantDisplayName), person.DisplayName)
				}
				return
			}
			require.ErrorIs(err, store.ErrPersonNotFound)
		})
	}
}

type conflictMutationServer struct {
	mu                  sync.Mutex
	body                []byte
	etag                string
	force412            bool
	delete412           bool
	deleteStatus        int
	timeoutPut          bool
	timeoutDelete       bool
	puts                int
	deletes             int
	gets                int
	reports             int
	lastPutBody         []byte
	lastIfMatch         string
	syncToken           string
	deleteRaceBody      []byte
	deleteRaceETag      string
	deleteRaceTombstone bool
	getFailures         int
	onGet               func(int)
}

func (f *conflictMutationServer) handler(t *testing.T) http.HandlerFunc {
	t.Helper()
	return func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		switch r.Method {
		case http.MethodPut:
			f.puts++
			body, err := io.ReadAll(r.Body)
			assert.NoError(t, err)
			f.lastPutBody = append([]byte(nil), body...)
			f.lastIfMatch = r.Header.Get("If-Match")
			if f.force412 {
				f.force412 = false
				w.WriteHeader(http.StatusPreconditionFailed)
				return
			}
			if len(f.body) == 0 {
				assert.Equal(t, "*", r.Header.Get("If-None-Match"))
			} else {
				assert.Equal(t, f.etag, r.Header.Get("If-Match"))
			}
			f.body = append([]byte(nil), body...)
			f.etag = `"server-` + string(rune('0'+f.puts)) + `"`
			if f.timeoutPut {
				f.timeoutPut = false
				f.mu.Unlock()
				<-r.Context().Done()
				f.mu.Lock()
				return
			}
			w.WriteHeader(http.StatusCreated)
		case http.MethodGet:
			f.gets++
			if f.onGet != nil {
				f.onGet(f.gets)
			}
			if f.getFailures > 0 {
				f.getFailures--
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			if len(f.body) == 0 {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			w.Header().Set("ETag", f.etag)
			_, err := w.Write(f.body)
			assert.NoError(t, err)
		case http.MethodDelete:
			f.deletes++
			f.lastIfMatch = r.Header.Get("If-Match")
			if f.deleteStatus != 0 {
				if f.deleteStatus == http.StatusTooManyRequests {
					w.Header().Set("Retry-After", "3600")
				}
				w.WriteHeader(f.deleteStatus)
				return
			}
			if f.delete412 {
				f.delete412 = false
				if f.deleteRaceTombstone {
					f.body = nil
					f.etag = ""
				} else if len(f.deleteRaceBody) > 0 {
					f.body = append([]byte(nil), f.deleteRaceBody...)
					f.etag = f.deleteRaceETag
				}
				w.WriteHeader(http.StatusPreconditionFailed)
				return
			}
			assert.Equal(t, f.etag, r.Header.Get("If-Match"))
			f.body = nil
			f.etag = ""
			if f.timeoutDelete {
				f.timeoutDelete = false
				f.mu.Unlock()
				<-r.Context().Done()
				f.mu.Lock()
				return
			}
			w.WriteHeader(http.StatusNoContent)
		case "REPORT":
			f.reports++
			events := ""
			if len(f.body) > 0 {
				events = cardResponseRaw("/books/personal/person.vcf", f.etag, escapedCardData(f.body))
			}
			writeDAVXML(t, w, syncResponse(events, f.syncToken))
		default:
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
	}
}

func oversizedConflictCard(uid string) []byte {
	prefix := []byte("BEGIN:VCARD\r\nVERSION:4.0\r\nUID:" + uid + "\r\nFN:Oversized\r\n")
	suffix := []byte("END:VCARD\r\n")
	body := make([]byte, 0, carddavrecord.MaxConflictSnapshotBytes)
	body = append(body, prefix...)
	remaining := carddavrecord.MaxConflictSnapshotBytes - len(prefix) - len(suffix)
	for remaining > 0 {
		const overhead = len("NOTE:\r\n")
		chunk := min(1<<20, remaining-overhead)
		body = append(body, "NOTE:"...)
		body = append(body, bytes.Repeat([]byte("x"), chunk)...)
		body = append(body, '\r', '\n')
		remaining -= overhead + chunk
	}
	body = append(body, suffix...)
	return body
}

func TestConditional412CapturesConflictAndKeepLocalRefetchesCurrentETag(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	require := require.New(t)

	fixture := &conflictMutationServer{}
	server := httptest.NewServer(fixture.handler(t))
	t.Cleanup(server.Close)
	service, st, personID, book := seededMutationServiceForServer(t, server)
	require.NoError(service.PublishPerson(t.Context(), personID))
	_, err := st.AddPersonContactPointContext(t.Context(), personID, store.PersonContactPointInput{
		AddressKind: store.ContactAddressEmail, OriginalValue: "alice-local@example.test",
		Envelope: store.ValueEnvelopeInput{Source: store.ProvenanceUser},
	})
	require.NoError(err)

	fixture.mu.Lock()
	fixture.body = conflictCard("person", "Alice Remote")
	fixture.etag = `"remote-2"`
	fixture.force412 = true
	fixture.mu.Unlock()

	err = service.PublishPerson(t.Context(), personID)
	var conflictErr *ConflictError
	require.ErrorAs(err, &conflictErr)
	publication, getErr := carddavrepo.New(st.Core()).GetPublication(t.Context(), personID)
	require.NoError(getErr)
	assert.Empty(publication.PendingOperation)
	conflicts, getErr := service.ListConflicts(t.Context())
	require.NoError(getErr)
	require.Len(conflicts, 1)
	assert.Equal(conflictErr.ID, conflicts[0].ID)
	assert.Contains(string(conflicts[0].LocalBody), "EMAIL:alice-local@example.test")
	assert.Equal(conflictCard("person", "Alice Remote"), conflicts[0].RemoteBody)
	fixture.mu.Lock()
	putsBeforeBlockedRetry := fixture.puts
	fixture.mu.Unlock()
	err = service.PublishPerson(t.Context(), personID)
	require.ErrorIs(err, ErrCardDAVConflictPending)
	fixture.mu.Lock()
	assert.Equal(putsBeforeBlockedRetry, fixture.puts, "unresolved mapping must block before network")
	fixture.mu.Unlock()

	fixture.mu.Lock()
	fixture.body = conflictCard("person", "Alice Even Newer")
	fixture.etag = `"remote-3"`
	fixture.timeoutPut = true
	getsBefore := fixture.gets
	fixture.mu.Unlock()
	_, err = st.DB().Exec(st.Rebind(`UPDATE carddav_address_books SET
		is_write_target = FALSE, is_subscribed = TRUE, can_update = TRUE WHERE id = ?`), book.ID)
	require.NoError(err)

	require.ErrorIs(service.ResolveConflict(t.Context(), conflictErr.ID, ResolutionKeepLocal), carddavrecord.ErrConflictStale)
	fixture.mu.Lock()
	assert.Equal(putsBeforeBlockedRetry, fixture.puts, "the user has not seen this card yet")
	fixture.mu.Unlock()
	refreshed, err := carddavrepo.New(st.Core()).GetConflict(t.Context(), conflictErr.ID)
	require.NoError(err)
	assert.Equal(conflictCard("person", "Alice Even Newer"), refreshed.RemoteBody, "the comparison shows the new card")

	service.dav().client.requestTimeout = 250 * time.Millisecond //nolint:kennlint // deadlinetest: the fixture withholds the mutation response until expiry to test recovery without replay
	require.Error(service.ResolveConflict(t.Context(), conflictErr.ID, ResolutionKeepLocal))
	fixture.mu.Lock()
	putsAfterTimeout := fixture.puts
	fixture.mu.Unlock()
	require.NoError(service.ResolveConflict(t.Context(), conflictErr.ID, ResolutionKeepLocal))
	fixture.mu.Lock()
	assert.GreaterOrEqual(fixture.gets, getsBefore+2, "resolution must preflight and recover with canonical GETs")
	assert.Equal(putsAfterTimeout, fixture.puts, "ambiguous resolution recovery must not replay PUT")
	assert.Equal(`"remote-3"`, fixture.lastIfMatch)
	assert.Equal(conflicts[0].LocalBody, fixture.lastPutBody)
	fixture.mu.Unlock()
	resolved, err := carddavrepo.New(st.Core()).GetConflict(t.Context(), conflictErr.ID)
	require.NoError(err)
	assert.Equal(carddavrecord.ConflictResolved, resolved.Status)
	assert.Equal(carddavrecord.ResolutionKeepLocal, resolved.Resolution)
}

func TestSyncSkipsConflictedPublicationAndStillAdvancesToken(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	require := require.New(t)

	fixture := &conflictMutationServer{}
	server := httptest.NewServer(fixture.handler(t))
	t.Cleanup(server.Close)
	service, st, personID, book := seededMutationServiceForServer(t, server)
	require.NoError(service.PublishPerson(t.Context(), personID))
	_, err := st.AddPersonContactPointContext(t.Context(), personID, store.PersonContactPointInput{
		AddressKind: store.ContactAddressEmail, OriginalValue: "alice-local@example.test",
		Envelope: store.ValueEnvelopeInput{Source: store.ProvenanceUser},
	})
	require.NoError(err)

	fixture.mu.Lock()
	fixture.body = conflictCard("person", "Alice Remote")
	fixture.etag = `"remote-2"`
	fixture.force412 = true
	fixture.syncToken = "token-after-conflict"
	fixture.mu.Unlock()
	_, err = st.DB().Exec(st.Rebind(`UPDATE carddav_address_books
		SET supports_sync_collection = TRUE WHERE id = ?`), book.ID)
	require.NoError(err)
	var conflictErr *ConflictError
	require.ErrorAs(service.PublishPerson(t.Context(), personID), &conflictErr)
	fixture.mu.Lock()
	putsBeforeSync := fixture.puts
	deletesBeforeSync := fixture.deletes
	fixture.mu.Unlock()

	_, err = service.Sync(t.Context(), SyncOptions{Full: true})
	require.NoError(err)
	books, err := carddavrepo.New(st.Core()).ListAddressBooks(t.Context(), carddavrecord.AllAccounts)
	require.NoError(err)
	for _, candidate := range books {
		if candidate.ID == book.ID {
			assert.Equal("token-after-conflict", candidate.SyncToken)
		}
	}
	fixture.mu.Lock()
	assert.Equal(putsBeforeSync, fixture.puts, "reconciliation must not replay a conflicted publication")
	assert.Equal(deletesBeforeSync, fixture.deletes)
	fixture.mu.Unlock()
}

func TestSyncAbortsPullAfterPendingPublicationRecoveryFailure(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	require := require.New(t)

	fixture := &conflictMutationServer{}
	server := httptest.NewServer(fixture.handler(t))
	t.Cleanup(server.Close)
	service, st, personID, book := seededMutationServiceForServer(t, server)
	require.NoError(service.PublishPerson(t.Context(), personID))
	_, err := st.AddPersonContactPointContext(t.Context(), personID, store.PersonContactPointInput{
		AddressKind: store.ContactAddressEmail, OriginalValue: "alice-local@example.test",
		Envelope: store.ValueEnvelopeInput{Source: store.ProvenanceUser},
	})
	require.NoError(err)
	fixture.mu.Lock()
	fixture.timeoutPut = true
	fixture.mu.Unlock()
	service.dav().client.requestTimeout = 250 * time.Millisecond //nolint:kennlint // deadlinetest: the fixture withholds the mutation response until expiry to test recovery without replay
	require.Error(service.PublishPerson(t.Context(), personID))
	pending, err := carddavrepo.New(st.Core()).GetPublication(t.Context(), personID)
	require.NoError(err)
	require.Equal(carddavrecord.MutationUpdate, pending.PendingOperation)

	fixture.mu.Lock()
	fixture.body = conflictCard("person", "Alice Divergent Remote")
	fixture.etag = `"remote-divergent"`
	fixture.getFailures = 1
	reportsBefore := fixture.reports
	fixture.mu.Unlock()

	_, err = service.Sync(t.Context(), SyncOptions{Full: true})
	var status *StatusError
	require.ErrorAs(err, &status)
	assert.Equal(http.StatusServiceUnavailable, status.StatusCode)
	fixture.mu.Lock()
	assert.Equal(reportsBefore, fixture.reports, "pull must not advance a mapping after recovery fails")
	fixture.mu.Unlock()
	stillPending, err := carddavrepo.New(st.Core()).GetPublication(t.Context(), personID)
	require.NoError(err)
	assert.Equal(pending.MappingRevision, stillPending.MappingRevision)
	assert.Equal(pending.PendingOperation, stillPending.PendingOperation)

	_, err = service.Sync(t.Context(), SyncOptions{Full: true})
	require.NoError(err)
	fixture.mu.Lock()
	assert.Greater(fixture.reports, reportsBefore, "a later successful recovery may proceed to pull")
	fixture.mu.Unlock()
	conflicts, err := service.ListConflicts(t.Context())
	require.NoError(err)
	require.Len(conflicts, 1)
	require.NoError(service.ResolveConflict(t.Context(), conflicts[0].ID, ResolutionKeepLocal))
	resolved, err := carddavrepo.New(st.Core()).GetConflict(t.Context(), conflicts[0].ID)
	require.NoError(err)
	assert.Equal(carddavrecord.ConflictResolved, resolved.Status)
	assert.Equal(carddavrecord.ResolutionKeepLocal, resolved.Resolution)
	resource, err := carddavrepo.New(st.Core()).GetResource(t.Context(), book.ID, book.CanonicalURL+"person.vcf")
	require.NoError(err)
	assert.Contains(string(resource.RemoteBody), "EMAIL:alice-local@example.test")
}

func seedLocalTombstoneConflict(
	t *testing.T, fixture *conflictMutationServer,
) (*Service, *store.Store, carddavrecord.AddressBook, *carddavrecord.Resource, *carddavrecord.Conflict) {
	t.Helper()
	server := httptest.NewServer(fixture.handler(t))
	t.Cleanup(server.Close)
	service, st, personID, book := seededMutationServiceForServer(t, server)
	fixture.body = conflictCard("person", "Alice Base")
	fixture.etag = `"remote-base"`
	_, err := service.Sync(t.Context(), SyncOptions{Full: true})
	require.NoError(t, err)
	mapping, err := carddavrepo.New(st.Core()).GetResource(t.Context(), book.ID, book.CanonicalURL+"person.vcf")
	require.NoError(t, err)
	person, err := st.GetPersonContext(t.Context(), personID)
	require.NoError(t, err)
	require.NoError(t, st.DeletePersonContext(t.Context(), personID, person.Revision))
	remoteBody := conflictCard("person", "Alice Remote")
	fixture.mu.Lock()
	fixture.body = append([]byte(nil), remoteBody...)
	fixture.etag = `"remote-race"`
	fixture.mu.Unlock()
	capture := carddavrecord.ConflictCapture{
		AddressBookID: book.ID, Href: mapping.Href,
		ExpectedMappingRevision: mapping.MappingRevision,
		BaseLocalHash:           mapping.LocalHash, LocalHash: mapping.LocalHash,
		BaseRemoteHash: mapping.RemoteSemanticHash, BaseRemoteETag: mapping.RemoteETag,
		RemoteETag: `"remote-race"`, RemoteBody: remoteBody,
		LocalTombstone: true,
	}
	conflict, err := st.RecordCardDAVConflictContext(t.Context(), capture)
	require.NoError(t, err)
	return service, st, book, mapping, conflict
}

func seedUnpublishConflict(
	t *testing.T, fixture *conflictMutationServer,
) (*Service, *store.Store, int64, carddavrecord.AddressBook, *carddavrecord.Resource, *carddavrecord.Conflict) {
	t.Helper()
	server := httptest.NewServer(fixture.handler(t))
	t.Cleanup(server.Close)
	service, st, personID, book := seededMutationServiceForServer(t, server)
	linkTelegramHandle(t, st, personID)
	require.NoError(t, service.SetBookRoles(t.Context(), book.ID, BookRoles{WriteTarget: true, Subscribed: true, ChatHandles: new(true)}))
	require.NoError(t, service.PublishPerson(t.Context(), personID))
	_, err := st.AddPersonContactPointContext(t.Context(), personID, store.PersonContactPointInput{
		AddressKind: store.ContactAddressEmail, OriginalValue: "alice-local@example.test",
		Envelope: store.ValueEnvelopeInput{Source: store.ProvenanceUser},
	})
	require.NoError(t, err)
	fixture.mu.Lock()
	fixture.body = conflictCard("person", "Alice Remote")
	fixture.etag = `"remote-unpublish"`
	fixture.delete412 = true
	fixture.mu.Unlock()

	var conflictErr *ConflictError
	require.ErrorAs(t, service.UnpublishPerson(t.Context(), personID), &conflictErr)
	mapping, err := carddavrepo.New(st.Core()).GetResource(t.Context(), book.ID, book.CanonicalURL+"person.vcf")
	require.NoError(t, err)
	require.NotNil(t, mapping.PersonID)
	conflict, err := carddavrepo.New(st.Core()).GetConflict(t.Context(), conflictErr.ID)
	require.NoError(t, err)
	require.True(t, conflict.LocalTombstone)
	return service, st, personID, book, mapping, conflict
}

func TestKeepLocalTombstoneTimeoutPersistsIntentAndRecoversWithoutReplay(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	require := require.New(t)

	fixture := &conflictMutationServer{timeoutDelete: true}
	service, st, book, mapping, conflict := seedLocalTombstoneConflict(t, fixture)
	service.dav().client.requestTimeout = 250 * time.Millisecond //nolint:kennlint // deadlinetest: the fixture withholds the mutation response until expiry to test recovery without replay

	require.Error(service.ResolveConflict(t.Context(), conflict.ID, ResolutionKeepLocal))
	pending, err := carddavrepo.New(st.Core()).GetConflict(t.Context(), conflict.ID)
	require.NoError(err)
	assert.Equal(carddavrecord.MutationDelete, pending.PendingOperation)
	assert.Equal(conflict.MappingRevision+1, pending.MappingRevision)
	assert.Equal(conflict.MappingRevision, pending.PreviousMappingRevision)
	assert.NotNil(pending.PendingStartedAt)
	fixture.mu.Lock()
	deletesAfterTimeout := fixture.deletes
	fixture.mu.Unlock()

	require.NoError(service.ResolveConflict(t.Context(), conflict.ID, ResolutionKeepLocal))
	fixture.mu.Lock()
	assert.Equal(deletesAfterTimeout, fixture.deletes, "ambiguous tombstone recovery must not replay DELETE")
	fixture.mu.Unlock()
	_, err = carddavrepo.New(st.Core()).GetResource(t.Context(), book.ID, mapping.Href)
	require.ErrorIs(err, carddavrecord.ErrResourceNotFound)
	resolved, err := carddavrepo.New(st.Core()).GetConflict(t.Context(), conflict.ID)
	require.NoError(err)
	assert.Equal(carddavrecord.ConflictResolved, resolved.Status)
}

func TestKeepLocalDeletionSparesCardThatChangedAfterReview(t *testing.T) {
	t.Parallel()
	for name, seed := range map[string]func(*testing.T, *conflictMutationServer) (*Service, *store.Store, int64){
		"deleted contact": func(t *testing.T, fixture *conflictMutationServer) (*Service, *store.Store, int64) {
			t.Helper()
			service, st, _, _, conflict := seedLocalTombstoneConflict(t, fixture)
			return service, st, conflict.ID
		},
		"unpublished contact": func(t *testing.T, fixture *conflictMutationServer) (*Service, *store.Store, int64) {
			t.Helper()
			service, st, _, _, _, conflict := seedUnpublishConflict(t, fixture)
			return service, st, conflict.ID
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			assert := assert.New(t)
			require := require.New(t)
			fixture := &conflictMutationServer{}
			service, st, id := seed(t, fixture)
			newer := conflictCard("person", "Alice Edited Again")
			fixture.mu.Lock()
			fixture.body, fixture.etag = newer, `"remote-newer"`
			fixture.delete412 = false
			deletes := fixture.deletes
			fixture.mu.Unlock()

			require.ErrorIs(service.ResolveConflict(t.Context(), id, ResolutionKeepLocal), carddavrecord.ErrConflictStale)
			fixture.mu.Lock()
			assert.Equal(deletes, fixture.deletes, "the user has not seen this card yet")
			fixture.mu.Unlock()
			refreshed, err := carddavrepo.New(st.Core()).GetConflict(t.Context(), id)
			require.NoError(err)
			assert.Equal(newer, refreshed.RemoteBody, "the comparison shows the new card")
			assert.True(refreshed.LocalTombstone)

			require.NoError(service.ResolveConflict(t.Context(), id, ResolutionKeepLocal))
			fixture.mu.Lock()
			assert.Equal(deletes+1, fixture.deletes)
			fixture.mu.Unlock()
		})
	}
}

func TestPullTombstoneCompletesTimedOutKeepLocalWithoutDeleteReplay(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	require := require.New(t)

	fixture := &conflictMutationServer{timeoutDelete: true, syncToken: "token-after-tombstone"}
	service, st, book, mapping, conflict := seedLocalTombstoneConflict(t, fixture)
	service.dav().client.requestTimeout = 250 * time.Millisecond //nolint:kennlint // deadlinetest: the fixture withholds the mutation response until expiry to test recovery without replay
	_, err := st.DB().Exec(st.Rebind(`UPDATE carddav_address_books
		SET supports_sync_collection = TRUE WHERE id = ?`), book.ID)
	require.NoError(err)

	require.Error(service.ResolveConflict(t.Context(), conflict.ID, ResolutionKeepLocal))
	fixture.mu.Lock()
	deletesAfterTimeout := fixture.deletes
	fixture.mu.Unlock()

	_, err = service.Sync(t.Context(), SyncOptions{Full: true})
	require.NoError(err)
	fixture.mu.Lock()
	assert.Equal(deletesAfterTimeout, fixture.deletes, "pull proof must not replay DELETE")
	fixture.mu.Unlock()
	_, err = carddavrepo.New(st.Core()).GetResource(t.Context(), book.ID, mapping.Href)
	require.ErrorIs(err, carddavrecord.ErrResourceNotFound)
	resolved, err := carddavrepo.New(st.Core()).GetConflict(t.Context(), conflict.ID)
	require.NoError(err)
	assert.Equal(carddavrecord.ConflictResolved, resolved.Status)
	assert.Equal(carddavrecord.ResolutionKeepLocal, resolved.Resolution)
	books, err := carddavrepo.New(st.Core()).ListAddressBooks(t.Context(), carddavrecord.AllAccounts)
	require.NoError(err)
	require.Len(books, 1)
	assert.Equal("token-after-tombstone", books[0].SyncToken)
}

func TestKeepLocalTombstoneDefinitiveRejectionRestoresFence(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	require := require.New(t)

	fixture := &conflictMutationServer{deleteStatus: http.StatusForbidden}
	service, st, book, mapping, conflict := seedLocalTombstoneConflict(t, fixture)
	before, err := carddavrepo.New(st.Core()).GetResource(t.Context(), book.ID, mapping.Href)
	require.NoError(err)

	err = service.ResolveConflict(t.Context(), conflict.ID, ResolutionKeepLocal)
	var status *StatusError
	require.ErrorAs(err, &status)
	assert.Equal(http.StatusForbidden, status.StatusCode)
	refreshed, getErr := carddavrepo.New(st.Core()).GetConflict(t.Context(), conflict.ID)
	require.NoError(getErr)
	assert.Empty(refreshed.PendingOperation)
	assert.Zero(refreshed.PreviousMappingRevision)
	after, getErr := carddavrepo.New(st.Core()).GetResource(t.Context(), book.ID, mapping.Href)
	require.NoError(getErr)
	assert.Equal(before.MappingRevision, after.MappingRevision)

	fixture.deleteStatus = 0
	require.NoError(service.ResolveConflict(t.Context(), conflict.ID, ResolutionKeepLocal))
}

func TestKeepLocalTombstoneThrottleClearsIntentAndPersistsGate(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	require := require.New(t)

	fixture := &conflictMutationServer{deleteStatus: http.StatusTooManyRequests}
	service, st, book, mapping, conflict := seedLocalTombstoneConflict(t, fixture)
	before, err := carddavrepo.New(st.Core()).GetResource(t.Context(), book.ID, mapping.Href)
	require.NoError(err)
	started := time.Now()

	err = service.ResolveConflict(t.Context(), conflict.ID, ResolutionKeepLocal)
	var status *StatusError
	require.ErrorAs(err, &status)
	assert.Equal(http.StatusTooManyRequests, status.StatusCode)
	refreshed, getErr := carddavrepo.New(st.Core()).GetConflict(t.Context(), conflict.ID)
	require.NoError(getErr)
	assert.Empty(refreshed.PendingOperation)
	after, getErr := carddavrepo.New(st.Core()).GetResource(t.Context(), book.ID, mapping.Href)
	require.NoError(getErr)
	assert.Equal(before.MappingRevision, after.MappingRevision)
	gate, getErr := carddavrepo.New(st.Core()).GetRetryAfter(t.Context(), carddavrecord.DefaultAccountID)
	require.NoError(getErr)
	require.NotNil(gate)
	assert.WithinDuration(started.Add(time.Hour), *gate, 5*time.Second)
}

func TestKeepLocalUnpublishConflictRetainsPersonAndClearsPublication(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	require := require.New(t)

	fixture := &conflictMutationServer{}
	service, st, personID, book, mapping, conflict := seedUnpublishConflict(t, fixture)

	require.NoError(service.ResolveConflict(t.Context(), conflict.ID, ResolutionKeepLocal))
	_, err := carddavrepo.New(st.Core()).GetResource(t.Context(), book.ID, mapping.Href)
	require.ErrorIs(err, carddavrecord.ErrResourceNotFound)
	_, err = carddavrepo.New(st.Core()).GetPublication(t.Context(), personID)
	require.ErrorIs(err, carddavrecord.ErrPublicationNotFound)
	_, err = st.GetPersonContext(t.Context(), personID)
	require.NoError(err)
	resolved, err := carddavrepo.New(st.Core()).GetConflict(t.Context(), conflict.ID)
	require.NoError(err)
	assert.Equal(carddavrecord.ConflictResolved, resolved.Status)
	assert.Equal(carddavrecord.ResolutionKeepLocal, resolved.Resolution)
}

func TestPullTombstoneCompletesTimedOutUnpublishAndRetainsPerson(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	require := require.New(t)

	fixture := &conflictMutationServer{timeoutDelete: true, syncToken: "token-after-unpublish"}
	service, st, personID, book, mapping, conflict := seedUnpublishConflict(t, fixture)
	service.dav().client.requestTimeout = 250 * time.Millisecond //nolint:kennlint // deadlinetest: the fixture withholds the mutation response until expiry to test recovery without replay
	_, err := st.DB().Exec(st.Rebind(`UPDATE carddav_address_books
		SET supports_sync_collection = TRUE WHERE id = ?`), book.ID)
	require.NoError(err)

	require.Error(service.ResolveConflict(t.Context(), conflict.ID, ResolutionKeepLocal))
	pending, err := carddavrepo.New(st.Core()).GetConflict(t.Context(), conflict.ID)
	require.NoError(err)
	require.Equal(carddavrecord.MutationDelete, pending.PendingOperation)
	fixture.mu.Lock()
	deletesAfterTimeout := fixture.deletes
	fixture.mu.Unlock()

	_, err = service.Sync(t.Context(), SyncOptions{Full: true})
	require.NoError(err)
	fixture.mu.Lock()
	assert.Equal(deletesAfterTimeout, fixture.deletes, "pull proof must not replay DELETE")
	fixture.mu.Unlock()
	_, err = carddavrepo.New(st.Core()).GetResource(t.Context(), book.ID, mapping.Href)
	require.ErrorIs(err, carddavrecord.ErrResourceNotFound)
	_, err = carddavrepo.New(st.Core()).GetPublication(t.Context(), personID)
	require.ErrorIs(err, carddavrecord.ErrPublicationNotFound)
	_, err = st.GetPersonContext(t.Context(), personID)
	require.NoError(err)
	resolved, err := carddavrepo.New(st.Core()).GetConflict(t.Context(), conflict.ID)
	require.NoError(err)
	assert.Equal(carddavrecord.ConflictResolved, resolved.Status)
	assert.Equal(carddavrecord.ResolutionKeepLocal, resolved.Resolution)
	books, err := carddavrepo.New(st.Core()).ListAddressBooks(t.Context(), carddavrecord.AllAccounts)
	require.NoError(err)
	require.Len(books, 1)
	assert.Equal("token-after-unpublish", books[0].SyncToken)
	setPublishPolicy(t, service, book.ID, "all")
	ids, err := carddavrepo.New(st.Core()).ListAutoPublishPersonIDs(t.Context(), book.AccountID)
	require.NoError(err)
	assert.NotContains(ids, personID)
}

func TestPullRefreshSupersedesTimedOutTombstoneIntentBeforeFreshDelete(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	require := require.New(t)

	fixture := &conflictMutationServer{timeoutDelete: true}
	service, st, book, mapping, conflict := seedLocalTombstoneConflict(t, fixture)
	service.dav().client.requestTimeout = 250 * time.Millisecond //nolint:kennlint // deadlinetest: the fixture withholds the mutation response until expiry to test recovery without replay
	require.Error(service.ResolveConflict(t.Context(), conflict.ID, ResolutionKeepLocal))
	pending, err := carddavrepo.New(st.Core()).GetConflict(t.Context(), conflict.ID)
	require.NoError(err)
	require.Equal(carddavrecord.MutationDelete, pending.PendingOperation)

	latest := conflictCard("person", "Alice Updated After Timeout")
	fixture.mu.Lock()
	fixture.body = append([]byte(nil), latest...)
	fixture.etag = `"remote-after-timeout"`
	deletesBeforeSync := fixture.deletes
	fixture.mu.Unlock()
	_, err = service.Sync(t.Context(), SyncOptions{Full: true})
	require.NoError(err)
	fixture.mu.Lock()
	assert.Equal(deletesBeforeSync, fixture.deletes, "pull must not replay the ambiguous DELETE")
	fixture.mu.Unlock()

	refreshed, err := carddavrepo.New(st.Core()).GetConflict(t.Context(), conflict.ID)
	require.NoError(err)
	assert.Equal(carddavrecord.ConflictUnresolved, refreshed.Status)
	assert.Empty(refreshed.PendingOperation)
	assert.Zero(refreshed.PreviousMappingRevision)
	assert.Nil(refreshed.PendingStartedAt)
	assert.Greater(refreshed.MappingRevision, pending.MappingRevision)
	assert.Equal(`"remote-after-timeout"`, refreshed.RemoteETag)
	assert.Equal(latest, refreshed.RemoteBody)
	afterPull, err := carddavrepo.New(st.Core()).GetResource(t.Context(), book.ID, mapping.Href)
	require.NoError(err)
	assert.Equal(refreshed.MappingRevision, afterPull.MappingRevision)

	require.NoError(service.ResolveConflict(t.Context(), conflict.ID, ResolutionKeepLocal))
	fixture.mu.Lock()
	assert.Equal(deletesBeforeSync+1, fixture.deletes, "explicit retry must issue one freshly fenced DELETE")
	assert.Equal(`"remote-after-timeout"`, fixture.lastIfMatch)
	fixture.mu.Unlock()
	_, err = carddavrepo.New(st.Core()).GetResource(t.Context(), book.ID, mapping.Href)
	require.ErrorIs(err, carddavrecord.ErrResourceNotFound)
}

func TestDirectConflictRefreshDoesNotSupersedePendingTombstoneIntent(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	require := require.New(t)

	fixture := &conflictMutationServer{timeoutDelete: true}
	service, st, book, mapping, conflict := seedLocalTombstoneConflict(t, fixture)
	service.dav().client.requestTimeout = 250 * time.Millisecond //nolint:kennlint // deadlinetest: the fixture withholds the mutation response until expiry to test recovery without replay
	require.Error(service.ResolveConflict(t.Context(), conflict.ID, ResolutionKeepLocal))
	pending, err := carddavrepo.New(st.Core()).GetConflict(t.Context(), conflict.ID)
	require.NoError(err)
	currentMapping, err := carddavrepo.New(st.Core()).GetResource(t.Context(), book.ID, mapping.Href)
	require.NoError(err)
	latest := conflictCard("person", "Direct Refresh")

	refreshed, err := st.RecordCardDAVConflictContext(t.Context(), carddavrecord.ConflictCapture{
		AddressBookID: book.ID, Href: mapping.Href,
		ExpectedMappingRevision: currentMapping.MappingRevision,
		BaseLocalHash:           currentMapping.LocalHash, LocalHash: pending.LocalHash,
		BaseRemoteHash: currentMapping.RemoteSemanticHash, BaseRemoteETag: currentMapping.RemoteETag,
		RemoteETag: `"direct-refresh"`, RemoteBody: latest, LocalTombstone: true,
	})
	require.NoError(err)
	assert.Equal(carddavrecord.MutationDelete, refreshed.PendingOperation)
	assert.Equal(pending.PreviousMappingRevision, refreshed.PreviousMappingRevision)
	assert.NotNil(refreshed.PendingStartedAt)
}

func TestKeepLocalTombstone412RefreshesConflictBeforeExplicitRetry(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	require := require.New(t)

	latest := conflictCard("person", "Alice Raced Again")
	fixture := &conflictMutationServer{
		delete412: true, deleteRaceBody: latest, deleteRaceETag: `"remote-latest"`,
	}
	service, st, _, _, conflict := seedLocalTombstoneConflict(t, fixture)

	var conflictErr *ConflictError
	require.ErrorAs(service.ResolveConflict(t.Context(), conflict.ID, ResolutionKeepLocal), &conflictErr)
	assert.Equal(conflict.ID, conflictErr.ID)
	refreshed, err := carddavrepo.New(st.Core()).GetConflict(t.Context(), conflict.ID)
	require.NoError(err)
	assert.Equal(carddavrecord.ConflictUnresolved, refreshed.Status)
	assert.Empty(refreshed.PendingOperation)
	assert.Equal(`"remote-latest"`, refreshed.RemoteETag)
	assert.Equal(latest, refreshed.RemoteBody)

	require.NoError(service.ResolveConflict(t.Context(), conflict.ID, ResolutionKeepLocal))
	fixture.mu.Lock()
	assert.Equal(2, fixture.deletes)
	assert.Equal(`"remote-latest"`, fixture.lastIfMatch)
	fixture.mu.Unlock()
}

func TestKeepLocalTombstoneCanonicalCommitHonorsBookFence(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	require := require.New(t)

	fixture := &conflictMutationServer{}
	service, st, book, mapping, conflict := seedLocalTombstoneConflict(t, fixture)
	fixture.mu.Lock()
	fencedGet := fixture.gets + 2
	fixture.onGet = func(gets int) {
		if gets != fencedGet {
			return
		}
		_, err := st.DB().Exec(st.Rebind(`UPDATE carddav_address_books
			SET sync_revision = sync_revision + 1 WHERE id = ?`), book.ID)
		require.NoError(err)
	}
	fixture.mu.Unlock()

	err := service.ResolveConflict(t.Context(), conflict.ID, ResolutionKeepLocal)
	require.ErrorIs(err, carddavrecord.ErrStalePlan)
	pending, err := carddavrepo.New(st.Core()).GetConflict(t.Context(), conflict.ID)
	require.NoError(err)
	assert.Equal(carddavrecord.ConflictUnresolved, pending.Status)
	assert.Equal(carddavrecord.MutationDelete, pending.PendingOperation)
	_, err = carddavrepo.New(st.Core()).GetResource(t.Context(), book.ID, mapping.Href)
	require.NoError(err)
}

func TestOversized412RestoresMappingFenceAndClearsKnownUnappliedIntent(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	require := require.New(t)

	fixture := &conflictMutationServer{}
	server := httptest.NewServer(fixture.handler(t))
	t.Cleanup(server.Close)
	service, st, personID, book := seededMutationServiceForServer(t, server)
	require.NoError(service.PublishPerson(t.Context(), personID))
	mapping, err := carddavrepo.New(st.Core()).GetResource(t.Context(), book.ID, book.CanonicalURL+"person.vcf")
	require.NoError(err)
	_, err = st.AddPersonContactPointContext(t.Context(), personID, store.PersonContactPointInput{
		AddressKind: store.ContactAddressEmail, OriginalValue: "oversized-local@example.test",
		Envelope: store.ValueEnvelopeInput{Source: store.ProvenanceUser},
	})
	require.NoError(err)
	fixture.mu.Lock()
	fixture.body = oversizedConflictCard("person")
	fixture.etag = `"oversized"`
	fixture.force412 = true
	fixture.mu.Unlock()

	err = service.PublishPerson(t.Context(), personID)
	require.ErrorIs(err, carddavrecord.ErrConflictTooLarge)
	after, err := carddavrepo.New(st.Core()).GetResource(t.Context(), book.ID, mapping.Href)
	require.NoError(err)
	assert.Equal(mapping.MappingRevision, after.MappingRevision)
	publication, err := carddavrepo.New(st.Core()).GetPublication(t.Context(), personID)
	require.NoError(err)
	assert.Empty(publication.PendingOperation)
	conflicts, err := service.ListConflicts(t.Context())
	require.NoError(err)
	assert.Empty(conflicts)
}

func TestOversizedCreateCollisionCanBeCanceledWithoutDeletingRemote(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	require := require.New(t)
	remoteBody := oversizedConflictCard("remote-owner")
	putCount := 0
	deleteCount := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodPut:
			putCount++
			w.WriteHeader(http.StatusPreconditionFailed)
		case http.MethodGet:
			w.Header().Set("ETag", `"remote-owner"`)
			_, err := w.Write(remoteBody)
			assert.NoError(err)
		case http.MethodDelete:
			deleteCount++
			w.WriteHeader(http.StatusNoContent)
		default:
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
	}))
	t.Cleanup(server.Close)
	service, st, personID, book := seededMutationServiceForServer(t, server)

	err := service.PublishPerson(t.Context(), personID)
	require.ErrorIs(err, carddavrecord.ErrConflictTooLarge)
	resource, err := carddavrepo.New(st.Core()).GetResource(t.Context(), book.ID, book.CanonicalURL+"person.vcf")
	require.NoError(err)
	assert.Equal(remoteBody, resource.RemoteBody)
	assert.Nil(resource.PersonID)
	assert.Equal(carddavrecord.MappingUnbound, resource.MappingStatus)
	assert.Equal(carddavrecord.GovernanceNone, resource.Governance)
	err = service.PublishPerson(t.Context(), personID)
	require.ErrorIs(err, carddavrecord.ErrPublicationMismatch)
	assert.Equal(1, putCount)
	require.NoError(service.UnpublishPerson(t.Context(), personID))
	_, err = carddavrepo.New(st.Core()).GetPublication(t.Context(), personID)
	require.ErrorIs(err, carddavrecord.ErrPublicationNotFound)
	assert.Equal(1, putCount)
	assert.Zero(deleteCount)
}

func TestOversizedAmbiguousRecoveryRebasesAndRetainsReadOnlyIntent(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	require := require.New(t)

	fixture := &conflictMutationServer{}
	server := httptest.NewServer(fixture.handler(t))
	t.Cleanup(server.Close)
	service, st, personID, book := seededMutationServiceForServer(t, server)
	require.NoError(service.PublishPerson(t.Context(), personID))
	_, err := st.AddPersonContactPointContext(t.Context(), personID, store.PersonContactPointInput{
		AddressKind: store.ContactAddressEmail, OriginalValue: "recovery-local@example.test",
		Envelope: store.ValueEnvelopeInput{Source: store.ProvenanceUser},
	})
	require.NoError(err)
	fixture.mu.Lock()
	fixture.timeoutPut = true
	fixture.mu.Unlock()
	service.dav().client.requestTimeout = 250 * time.Millisecond //nolint:kennlint // deadlinetest: the fixture withholds the mutation response until expiry to test recovery without replay
	require.Error(service.PublishPerson(t.Context(), personID))
	// The short deadline above exercises an ambiguous write. Recovery reads a
	// deliberately oversized response and needs the normal request deadline.
	service.dav().client.requestTimeout = 5 * time.Second
	pending, err := carddavrepo.New(st.Core()).GetPublication(t.Context(), personID)
	require.NoError(err)
	require.Equal(carddavrecord.MutationUpdate, pending.PendingOperation)
	fixture.mu.Lock()
	fixture.body = oversizedConflictCard("person")
	fixture.etag = `"oversized-recovery"`
	putsBeforeRecovery := fixture.puts
	fixture.mu.Unlock()

	err = service.PublishPerson(t.Context(), personID)
	require.ErrorIs(err, carddavrecord.ErrConflictTooLarge)
	after, err := carddavrepo.New(st.Core()).GetResource(t.Context(), book.ID, book.CanonicalURL+"person.vcf")
	require.NoError(err)
	assert.Equal(pending.PreviousMappingRevision, after.MappingRevision)
	rebased, err := carddavrepo.New(st.Core()).GetPublication(t.Context(), personID)
	require.NoError(err)
	assert.Equal(pending.PendingOperation, rebased.PendingOperation)
	assert.Equal(pending.OutgoingBody, rebased.OutgoingBody)
	assert.Equal(pending.RemoteETag, rebased.RemoteETag)
	assert.Equal(pending.MutationRevision, rebased.MutationRevision)
	assert.Equal(pending.PreviousMappingRevision, rebased.MappingRevision)
	assert.Equal(pending.PreviousMappingRevision, rebased.PreviousMappingRevision)

	err = service.PublishPerson(t.Context(), personID)
	require.ErrorIs(err, carddavrecord.ErrConflictTooLarge)
	fixture.mu.Lock()
	assert.Equal(putsBeforeRecovery, fixture.puts, "oversized ambiguous recovery must remain read-only")
	fixture.mu.Unlock()
}

func TestResolveConflictRejectsChoicesOutsideExactContract(t *testing.T) {
	t.Parallel()
	service := &Service{}
	err := service.ResolveConflict(t.Context(), 1, ResolutionChoice("merge"))
	require.ErrorIs(t, err, ErrInvalidResolutionChoice)
}

func TestConditionalDelete412KeepRemoteRevalidatesCanonicalCard(t *testing.T) {
	t.Parallel()
	for _, invalid := range []bool{false, true} {
		t.Run(fmt.Sprintf("invalid=%t", invalid), func(t *testing.T) {
			t.Parallel()
			assert := assert.New(t)
			require := require.New(t)

			fixture := &conflictMutationServer{}
			server := httptest.NewServer(fixture.handler(t))
			t.Cleanup(server.Close)
			service, st, personID, book := seededMutationServiceForServer(t, server)
			require.NoError(service.PublishPerson(t.Context(), personID))
			fixture.mu.Lock()
			// Change residue without displacing the locally owned name.
			fixture.body = bytes.Replace(fixture.body, []byte("END:VCARD"), []byte("X-REMOTE:first\r\nEND:VCARD"), 1)
			if invalid {
				fixture.body = bytes.Replace(fixture.body, []byte("END:VCARD"), []byte("EMAIL;PREF=0:invalid@example.test\r\nEND:VCARD"), 1)
			}
			fixture.etag = `"remote-2"`
			fixture.delete412 = true
			fixture.mu.Unlock()

			err := service.UnpublishPerson(t.Context(), personID)
			var conflictErr *ConflictError
			require.ErrorAs(err, &conflictErr)
			conflict, err := carddavrepo.New(st.Core()).GetConflict(t.Context(), conflictErr.ID)
			require.NoError(err)
			assert.True(conflict.LocalTombstone)
			assert.False(conflict.RemoteTombstone)
			assert.Equal(fixture.body, conflict.RemoteBody)
			fixture.mu.Lock()
			requestsBefore := fixture.puts + fixture.gets + fixture.deletes
			fixture.body = bytes.Replace(conflict.RemoteBody, []byte("X-REMOTE:first"), []byte("X-REMOTE:second"), 1)
			fixture.etag = `"remote-3"`
			fixture.mu.Unlock()

			require.ErrorIs(service.ResolveConflict(t.Context(), conflict.ID, ResolutionKeepRemote),
				carddavrecord.ErrConflictStale)
			unresolved, err := carddavrepo.New(st.Core()).GetConflict(t.Context(), conflict.ID)
			require.NoError(err)
			assert.Equal(carddavrecord.ConflictUnresolved, unresolved.Status)
			fixture.mu.Lock()
			fixture.body = conflict.RemoteBody
			fixture.etag = conflict.RemoteETag
			fixture.mu.Unlock()
			if invalid {
				require.ErrorIs(service.ResolveConflict(t.Context(), conflict.ID, ResolutionKeepRemote), carddavrecord.ErrRemoteInvalid)
				unresolved, err = carddavrepo.New(st.Core()).GetConflict(t.Context(), conflict.ID)
				require.NoError(err)
				assert.Equal(carddavrecord.ConflictUnresolved, unresolved.Status)
				publication, err := carddavrepo.New(st.Core()).GetPublication(t.Context(), personID)
				require.NoError(err)
				assert.False(publication.Desired)
				return
			}
			require.NoError(service.ResolveConflict(t.Context(), conflict.ID, ResolutionKeepRemote))
			fixture.mu.Lock()
			assert.Equal(requestsBefore+2, fixture.puts+fixture.gets+fixture.deletes)
			fixture.mu.Unlock()
			mapping, err := carddavrepo.New(st.Core()).GetResource(t.Context(), book.ID, book.CanonicalURL+"person.vcf")
			require.NoError(err)
			assert.Equal(conflict.RemoteBody, mapping.RemoteBody)
			_, err = st.GetPersonContext(t.Context(), personID)
			require.NoError(err)
			resolved, err := carddavrepo.New(st.Core()).GetConflict(t.Context(), conflict.ID)
			require.NoError(err)
			assert.Equal(carddavrecord.ResolutionKeepRemote, resolved.Resolution)
			publication, err := carddavrepo.New(st.Core()).GetPublication(t.Context(), personID)
			require.NoError(err)
			assert.True(publication.Desired)
			assert.Empty(publication.PendingOperation)
			fixture.mu.Lock()
			deletesBeforeReconcile := fixture.deletes
			fixture.mu.Unlock()
			require.NoError(service.ReconcilePublications(t.Context()))
			fixture.mu.Lock()
			assert.Equal(deletesBeforeReconcile, fixture.deletes, "keep-remote must cancel the stale unpublish")
			fixture.mu.Unlock()
		})
	}
}

func TestPullRefreshPreservesUnpublishTombstoneUntilKeepRemoteCancelsIt(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	require := require.New(t)

	fixture := &conflictMutationServer{}
	server := httptest.NewServer(fixture.handler(t))
	t.Cleanup(server.Close)
	service, st, personID, _ := seededMutationServiceForServer(t, server)
	require.NoError(service.PublishPerson(t.Context(), personID))
	fixture.mu.Lock()
	fixture.body = bytes.Replace(fixture.body, []byte("END:VCARD"), []byte("X-REMOTE:first\r\nEND:VCARD"), 1)
	fixture.etag = `"remote-2"`
	fixture.delete412 = true
	fixture.mu.Unlock()

	var conflictErr *ConflictError
	require.ErrorAs(service.UnpublishPerson(t.Context(), personID), &conflictErr)
	person, err := st.GetPersonContext(t.Context(), personID)
	require.NoError(err)
	_, err = st.UpdatePersonDisplayNameContext(t.Context(), personID, person.Revision, new("Alice Local After Unpublish"))
	require.NoError(err)
	fixture.mu.Lock()
	latest := bytes.Replace(fixture.body, []byte("X-REMOTE:first"), []byte("X-REMOTE:second"), 1)
	fixture.body = latest
	fixture.etag = `"remote-3"`
	fixture.mu.Unlock()
	_, err = service.Sync(t.Context(), SyncOptions{Full: true})
	require.NoError(err)

	refreshed, err := carddavrepo.New(st.Core()).GetConflict(t.Context(), conflictErr.ID)
	require.NoError(err)
	assert.True(refreshed.LocalTombstone)
	assert.Equal(latest, refreshed.RemoteBody)
	require.NoError(service.ResolveConflict(t.Context(), refreshed.ID, ResolutionKeepRemote))
	publication, err := carddavrepo.New(st.Core()).GetPublication(t.Context(), personID)
	require.NoError(err)
	assert.True(publication.Desired)
	assert.Empty(publication.PendingOperation)
	fixture.mu.Lock()
	deletesBeforeReconcile := fixture.deletes
	fixture.mu.Unlock()
	require.NoError(service.ReconcilePublications(t.Context()))
	fixture.mu.Lock()
	assert.Equal(deletesBeforeReconcile, fixture.deletes)
	fixture.mu.Unlock()
}

func TestConditionalDelete412WithCanonicalTombstoneCommitsCleanup(t *testing.T) {
	t.Parallel()
	require := require.New(t)

	fixture := &conflictMutationServer{}
	server := httptest.NewServer(fixture.handler(t))
	t.Cleanup(server.Close)
	service, st, personID, book := seededMutationServiceForServer(t, server)
	require.NoError(service.PublishPerson(t.Context(), personID))
	fixture.mu.Lock()
	fixture.delete412 = true
	fixture.deleteRaceTombstone = true
	fixture.mu.Unlock()

	require.NoError(service.UnpublishPerson(t.Context(), personID))
	_, err := carddavrepo.New(st.Core()).GetResource(t.Context(), book.ID, book.CanonicalURL+"person.vcf")
	require.ErrorIs(err, carddavrecord.ErrResourceNotFound)
	_, err = carddavrepo.New(st.Core()).GetPublication(t.Context(), personID)
	require.ErrorIs(err, carddavrecord.ErrPublicationNotFound)
	conflicts, err := service.ListConflicts(t.Context())
	require.NoError(err)
	assert.Empty(t, conflicts)
}

func TestAmbiguousUpdateRecoveryCapturesConflictWithoutReplay(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	require := require.New(t)

	fixture := &mutationFixture{}
	service, st, personID, _ := seededMutationService(t, fixture)
	require.NoError(service.PublishPerson(t.Context(), personID))
	_, err := st.AddPersonContactPointContext(t.Context(), personID, store.PersonContactPointInput{
		AddressKind: store.ContactAddressEmail, OriginalValue: "alice-local@example.test",
		Envelope: store.ValueEnvelopeInput{Source: store.ProvenanceUser},
	})
	require.NoError(err)
	fixture.timeout = true
	service.dav().client.requestTimeout = 250 * time.Millisecond //nolint:kennlint // deadlinetest: the fixture withholds the mutation response until expiry to test recovery without replay
	require.Error(service.PublishPerson(t.Context(), personID))
	putsBeforeRecovery := fixture.puts
	fixture.mu.Lock()
	fixture.body = conflictCard("person", "Alice Remote After Timeout")
	fixture.etag = `"remote-after-timeout"`
	fixture.mu.Unlock()

	err = service.PublishPerson(t.Context(), personID)
	var conflictErr *ConflictError
	require.ErrorAs(err, &conflictErr)
	assert.Equal(putsBeforeRecovery, fixture.puts, "ambiguous mapped recovery must remain read-only")
	conflict, err := carddavrepo.New(st.Core()).GetConflict(t.Context(), conflictErr.ID)
	require.NoError(err)
	assert.Contains(string(conflict.RemoteBody), "FN:Alice Remote After Timeout")
	assert.Contains(string(conflict.RemoteBody), "PRODID:-//Server//EN")
	assert.Contains(string(conflict.LocalBody), "EMAIL:alice-local@example.test")
}

func TestKeepLocalRecordsLineMappingSoNextSyncDoesNotDuplicateEmail(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	require := require.New(t)

	fixture := &mutationFixture{}
	service, st, personID, _ := seededMutationService(t, fixture)
	require.NoError(service.PublishPerson(t.Context(), personID))
	_, err := service.Sync(t.Context(), SyncOptions{Full: true})
	require.NoError(err)

	addProjectedEmail(t, st, personID)
	fixture.mu.Lock()
	fixture.body = bytes.Replace(fixture.body, []byte("FN:Alice Example"), []byte("FN:Alice Renamed"), 1)
	fixture.etag = `"remote-renamed"`
	fixture.mu.Unlock()

	_, err = service.Sync(t.Context(), SyncOptions{Full: true})
	require.NoError(err)
	conflicts, err := service.ListConflicts(t.Context())
	require.NoError(err)
	require.Len(conflicts, 1)
	require.NoError(service.ResolveConflict(t.Context(), conflicts[0].ID, ResolutionKeepLocal))
	fixture.mu.Lock()
	assert.Equal(1, strings.Count(string(fixture.body), "alice.updated@example.test"))
	fixture.mu.Unlock()

	_, err = service.Sync(t.Context(), SyncOptions{Full: true})
	require.NoError(err)
	fixture.mu.Lock()
	defer fixture.mu.Unlock()
	assert.Equal(1, strings.Count(string(fixture.body), "alice.updated@example.test"), string(fixture.body))
}

func TestRemoteContactImportPreservesMetadata(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, first, second, value, before, after, next string
		kind                                            store.ContactAddressKind
		localKind                                       store.ContactAddressKind
		localValue                                      string
		derived, decoded, legacy                        bool
		wantValues                                      []string
	}{
		{name: "email", wantValues: []string{"e1@example.test", "$value", "+12025550101"}, first: "TEL;TYPE=cell:+12025550101", before: "e2@example.test", after: "e2b@example.test", next: "e2c@example.test", value: "e2b@example.test", kind: store.ContactAddressEmail},
		{name: "phone", wantValues: []string{"e1@example.test", "e2@example.test", "$value"}, first: "TEL;TYPE=cell:+12025550101", before: "TEL;TYPE=cell:+12025550101", after: "TEL;TYPE=work:tel:+12025550103", next: "TEL;TYPE=work:tel:+12025550104", value: "+12025550103", kind: store.ContactAddressPhone},
		{name: "metadata-email", first: "EMAIL;TYPE=home,work;X-LABEL=first:a@example.test", second: "EMAIL;TYPE=home,work;X-LABEL=second;PREF=1:b@example.test", value: "b@example.test", kind: store.ContactAddressEmail},
		{name: "whitespace-pref", first: "EMAIL;TYPE=home,work;X-LABEL=first:a@example.test", second: "EMAIL;TYPE=home,work;X-LABEL=second;PREF=\" 1 \":b@example.test", value: "b@example.test", kind: store.ContactAddressEmail},
		{name: "pref-01", first: "EMAIL;TYPE=home,work;X-LABEL=first:a@example.test", second: "EMAIL;TYPE=home,work;X-LABEL=second;PREF=01:b@example.test", value: "b@example.test", kind: store.ContactAddressEmail},
		{name: "phone-extension", first: "TEL;TYPE=home,work;X-LABEL=first;VALUE=uri:tel:+12025550101", second: "TEL;TYPE=home,work;X-LABEL=second;PREF=1;VALUE=uri:tel:+12025550102;ext=42", value: "+12025550102", kind: store.ContactAddressPhone},
		{name: "legacy-phone-extension", before: "EMAIL:e2@example.test", after: "EMAIL:e2b@example.test\r\nTEL:+12025550103\\;ext=42", value: "+12025550103", kind: store.ContactAddressPhone, legacy: true},
		{name: "local-email", before: "e2@example.test", after: "e2b@example.test", value: "e2b@example.test", kind: store.ContactAddressEmail, localKind: store.ContactAddressEmail, localValue: "alice-local@example.test"},
		{name: "local-phone", before: "e2@example.test", after: "e2b@example.test", value: "e2b@example.test", kind: store.ContactAddressEmail, localKind: store.ContactAddressPhone, localValue: "+1 (202) 555-0101"},
		{name: "derived-name", before: "e2@example.test", after: "e2b@example.test", value: "e2b@example.test", kind: store.ContactAddressEmail, derived: true},
		{name: "decoded-properties", wantValues: []string{"e1@example.test", "e2b@example.test", "+12025550103"}, before: "EMAIL:e2@example.test", after: "EMAIL;VALUE=uri:MAILTO:e2b@example.test\r\nTEL;VALUE=text:TeL:+12025550103", value: "e2b@example.test", kind: store.ContactAddressEmail, decoded: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			assert := assert.New(t)
			require := require.New(t)
			initial := publishedImportCard()
			if tc.first != "" {
				initial = bytes.Replace(initial, []byte("END:VCARD"), []byte(tc.first+"\r\n"+tc.second+"\r\nEND:VCARD"), 1)
			}
			fixture, service, st, personID := publishedImportFixture(t, initial)
			var added *store.PersonContactPoint
			var names []store.PersonName
			if tc.localValue != "" {
				var err error
				added, err = st.AddPersonContactPointContext(t.Context(), personID, store.PersonContactPointInput{AddressKind: tc.localKind, OriginalValue: tc.localValue, Envelope: store.ValueEnvelopeInput{Source: store.ProvenanceUser}})
				require.NoError(err)
				require.NoError(service.ReconcilePublications(t.Context()))
			}
			if tc.derived {
				current, err := st.ListPersonNamesContext(t.Context(), personID, true)
				require.NoError(err)
				for _, name := range current {
					require.NoError(st.SupersedePersonNameContext(t.Context(), personID, name.Envelope.ID, nil))
				}
				_, err = st.AddPersonNameContext(t.Context(), personID, store.PersonNameInput{NameKind: store.PersonNameStructured, GivenName: new("Casey"), FamilyName: new("Example"), Envelope: store.ValueEnvelopeInput{Source: store.ProvenanceUser}})
				require.NoError(err)
				require.NoError(service.ReconcilePublications(t.Context()))
				names, err = st.ListPersonNamesContext(t.Context(), personID, true)
				require.NoError(err)
			}
			check := func(value string) {
				points, err := st.ListPersonContactPointsContext(t.Context(), personID, true)
				require.NoError(err)
				var values []string
				found := false
				for _, point := range points {
					values = append(values, point.OriginalValue)
					if point.OriginalValue == value {
						assert.Equal(tc.kind, point.AddressKind)
						found = true
					}
					if added != nil && point.Envelope.ID == added.Envelope.ID {
						assert.Equal(*added, point)
					}
				}
				require.True(found)
				if added != nil {
					assert.Contains(values, added.OriginalValue)
				}
				if tc.wantValues != nil {
					want := make([]string, len(tc.wantValues))
					for i, expected := range tc.wantValues {
						want[i] = strings.ReplaceAll(expected, "$value", value)
					}
					assert.ElementsMatch(want, values)
				}
			}
			puts := fixture.puts
			before, after, updatedValue := tc.before, tc.after, tc.value
			if tc.second != "" {
				check(tc.value)
				before = tc.second
				updatedValue = strings.ReplaceAll(strings.ReplaceAll(tc.value, "b@example.test", "updated@example.test"), "+12025550102", "+12025550103")
				after = strings.ReplaceAll(tc.second, tc.value, updatedValue)
				after = strings.ReplaceAll(strings.ReplaceAll(after, "PREF=1", "PREF=2"), "PREF=\" 1 \"", "PREF=\" 2 \"")
			}
			edited := bytes.Replace(fixture.body, []byte(before), []byte(after), 1)
			require.NotEqual(fixture.body, edited)
			if tc.legacy {
				edited = bytes.Replace(edited, []byte("VERSION:4.0"), []byte("VERSION:3.0"), 1)
			}
			fixture.setRemote(edited, `"remote-2"`)
			for range 2 {
				_, err := service.Sync(t.Context(), SyncOptions{Full: true})
				require.NoError(err)
				require.NoError(service.ReconcilePublications(t.Context()))
				if !tc.decoded && !tc.legacy {
					assert.Equal(puts, fixture.puts)
					assert.Equal(edited, fixture.body)
				}
			}
			if tc.legacy {
				_, err := st.AddPersonContactPointContext(t.Context(), personID, store.PersonContactPointInput{
					AddressKind: store.ContactAddressEmail, OriginalValue: "local@example.test", Envelope: store.ValueEnvelopeInput{Source: store.ProvenanceUser},
				})
				require.NoError(err)
				require.NoError(service.ReconcilePublications(t.Context()))
				assert.Contains(string(fixture.body), "TEL:+12025550103\\;ext=42")
			}
			check(updatedValue)
			conflicts, err := service.ListConflicts(t.Context())
			require.NoError(err)
			assert.Empty(conflicts)
			if tc.derived {
				current, err := st.ListPersonNamesContext(t.Context(), personID, true)
				require.NoError(err)
				assert.Equal(names, current)
			} else {
				person, err := st.GetPersonContext(t.Context(), personID)
				require.NoError(err)
				assert.Equal(new("Alice"), person.DisplayName)
			}
			if tc.next != "" {
				fixture.setRemote(bytes.Replace(fixture.body, []byte(after), []byte(tc.next), 1), `"remote-3"`)
				_, err = service.Sync(t.Context(), SyncOptions{Full: true})
				require.NoError(err)
				require.NoError(service.ReconcilePublications(t.Context()))
				assert.Equal(puts, fixture.puts)
				value := tc.next
				if tc.name == "phone" {
					value = "+12025550104"
				}
				check(value)
			}
			if tc.second != "" {
				_, err = st.AddPersonContactPointContext(t.Context(), personID, store.PersonContactPointInput{AddressKind: store.ContactAddressEmail, OriginalValue: "local@example.test", Envelope: store.ValueEnvelopeInput{Source: store.ProvenanceUser}})
				require.NoError(err)
				require.NoError(service.ReconcilePublications(t.Context()))
				assert.Contains(string(fixture.body), "local@example.test")
				assert.Contains(string(fixture.body), tc.first+"\r\n")
				assert.Contains(string(fixture.body), after+"\r\n")
			}
		})
	}
}

func TestPublishedImportLocalRenameSurvivesRemoteRename(t *testing.T) {
	t.Parallel()
	for _, published := range []bool{false, true} {
		t.Run(fmt.Sprintf("local rename published=%t", published), func(t *testing.T) {
			t.Parallel()
			assert := assert.New(t)
			require := require.New(t)
			fixture, service, st, personID := publishedImportFixture(t)
			person, err := st.GetPersonContext(t.Context(), personID)
			require.NoError(err)
			_, err = st.UpdatePersonDisplayNameContext(t.Context(), personID, person.Revision, new("Alice Local"))
			require.NoError(err)
			if published {
				require.NoError(service.ReconcilePublications(t.Context()))
				fixture.setRemote(bytes.Replace(fixture.body, []byte("e2@example.test"), []byte("e2b@example.test"), 1), `"email-edit"`)
				_, err = service.Sync(t.Context(), SyncOptions{Full: true})
				require.NoError(err)
			}
			fixture.setRemote(bytes.Replace(fixture.body, []byte("FN:Alice"), []byte("FN:Alice Remote"), 1), `"remote-2"`)
			_, err = service.Sync(t.Context(), SyncOptions{Full: true})
			require.NoError(err)
			person, err = st.GetPersonContext(t.Context(), personID)
			require.NoError(err)
			assert.Equal(new("Alice Local"), person.DisplayName)
			names, err := st.ListPersonNamesContext(t.Context(), personID, true)
			require.NoError(err)
			require.Len(names, 1)
			if published {
				assert.Equal("Alice Remote", names[0].OriginalValue)
			} else {
				assert.Equal("Alice", names[0].OriginalValue)
			}
			conflicts, err := service.ListConflicts(t.Context())
			require.NoError(err)
			if published {
				assert.Empty(conflicts)
				fixture.setRemote(bytes.Replace(fixture.body, []byte("FN:Alice Remote"), []byte("FN:Alice Local"), 1), `"coincidence"`)
				_, err = service.Sync(t.Context(), SyncOptions{Full: true})
				require.NoError(err)
				conflicts, err = service.ListConflicts(t.Context())
				require.NoError(err)
				assert.Empty(conflicts)

				fixture.setRemote(bytes.Replace(fixture.body, []byte("FN:Alice Local"), []byte("FN:Alice Final"), 1), `"after-coincidence"`)
				_, err = service.Sync(t.Context(), SyncOptions{Full: true})
				require.NoError(err)

				person, err = st.GetPersonContext(t.Context(), personID)
				require.NoError(err)
				assert.Equal(new("Alice Local"), person.DisplayName)
				names, err = st.ListPersonNamesContext(t.Context(), personID, true)
				require.NoError(err)
				require.Len(names, 1)
				assert.Equal("Alice Final", names[0].OriginalValue)
			} else {
				require.Len(conflicts, 1)
			}
		})
	}
}

func publishedImportCard() []byte {
	return bytes.Replace(conflictCardWithEmail("person", "Alice", "e1@example.test"), []byte("END:VCARD"), []byte("EMAIL:e2@example.test\r\nEND:VCARD"), 1)
}

func publishedImportFixture(t *testing.T, bodies ...[]byte) (*mutationFixture, *Service, *store.Store, int64) {
	t.Helper()
	body := publishedImportCard()
	if len(bodies) > 0 {
		body = bodies[0]
	}
	fixture, service, st, personID := syncedImportFixture(t, body)
	require.NoError(t, service.PublishPerson(t.Context(), personID))
	return fixture, service, st, personID
}

func syncedImportFixture(t *testing.T, body []byte) (*mutationFixture, *Service, *store.Store, int64) {
	t.Helper()
	fixture := &mutationFixture{body: body, etag: `"remote-1"`}
	server := httptest.NewServer(fixture.handler(t))
	t.Cleanup(server.Close)
	service, st, book := newPullService(t, server, false)
	_, err := service.Sync(t.Context(), SyncOptions{Full: true})
	require.NoError(t, err)
	mapping, err := carddavrepo.New(st.Core()).GetResource(t.Context(), book.ID, book.CanonicalURL+"person.vcf")
	require.NoError(t, err)
	require.NotNil(t, mapping.PersonID)
	return fixture, service, st, *mapping.PersonID
}

func (f *mutationFixture) setRemote(body []byte, etag string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.body, f.etag = body, etag
}

func TestRemoteEditAcrossPublishedBooksCreatesConflict(t *testing.T) {
	t.Parallel()
	for _, merge := range []bool{true, false} {
		t.Run(fmt.Sprintf("merge=%t", merge), func(t *testing.T) {
			t.Parallel()
			assert := assert.New(t)
			require := require.New(t)
			primary := &mutationFixture{body: publishedImportCard(), etag: `"primary-1"`}
			secondary := &mutationFixture{body: conflictCardWithEmail("other", "Alice Other", "other@example.test"), etag: `"secondary-1"`, href: "/books/other/person.vcf"}
			if !merge {
				secondary.body = nil
				secondary.etag = ""
			}
			primaryHandler, secondaryHandler := primary.handler(t), secondary.handler(t)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if strings.HasPrefix(r.URL.Path, "/books/other/") {
					secondaryHandler(w, r)
				} else {
					primaryHandler(w, r)
				}
			}))
			t.Cleanup(server.Close)
			service, st, primaryBook := newPullService(t, server, false)
			allowed := true
			_, books, err := st.ReplaceCardDAVDiscoveryContext(t.Context(), store.CardDAVDiscoveryInput{
				BaseURL: server.URL, Username: "alice", PrincipalURL: server.URL + "/principal/", HomeURL: server.URL + "/books/",
				Books: []store.CardDAVDiscoveredBook{
					{CanonicalURL: primaryBook.CanonicalURL, DisplayName: "Personal", SupportsMultiget: true, CanCreate: &allowed},
					{CanonicalURL: server.URL + "/books/other/", DisplayName: "Other", DiscoveryIndex: 1, SupportsMultiget: true, CanCreate: &allowed},
				},
			})
			require.NoError(err)
			require.Len(books, 2)
			require.NoError(st.SetCardDAVBookRolesContext(t.Context(), books[1].ID, store.CardDAVBookRoles{IsSubscribed: true, IsWriteTarget: !merge}, nil))
			_, err = service.Sync(t.Context(), SyncOptions{Full: true})
			require.NoError(err)
			first, err := carddavrepo.New(st.Core()).GetResource(t.Context(), books[0].ID, books[0].CanonicalURL+"person.vcf")
			require.NoError(err)
			require.NotNil(first.PersonID)
			survivor, err := st.GetPersonContext(t.Context(), *first.PersonID)
			require.NoError(err)
			if merge {
				second, err := carddavrepo.New(st.Core()).GetResource(t.Context(), books[1].ID, books[1].CanonicalURL+"person.vcf")
				require.NoError(err)
				require.NotNil(second.PersonID)
				absorbed, err := st.GetPersonContext(t.Context(), *second.PersonID)
				require.NoError(err)
				_, err = st.MergePersonsContext(t.Context(), store.PersonMergeRequest{SurvivorID: survivor.ID, AbsorbedID: absorbed.ID, ExpectedSurvivorRevision: survivor.Revision, ExpectedAbsorbedRevision: absorbed.Revision, Actor: "test", IdempotencyKey: "cross-book-merge"})
				require.NoError(err)
			}
			require.NoError(service.PublishPerson(t.Context(), survivor.ID))
			before, err := st.ListPersonContactPointsContext(t.Context(), survivor.ID, true)
			require.NoError(err)
			editedFixture := secondary
			beforeValue, afterValue := "e2@example.test", "e2b@example.test"
			if merge {
				require.Len(before, 3)
				require.Equal(1, strings.Count(string(primary.body), "other@example.test"))
				editedFixture = primary
				beforeValue, afterValue = "EMAIL:other@example.test\r\n", "EMAIL:edited@example.test\r\n"
			}
			snapshot, err := st.LoadPersonVCardSnapshotContext(t.Context(), survivor.ID)
			require.NoError(err)
			edited := bytes.Replace(editedFixture.body, []byte(beforeValue), []byte(afterValue), 1)
			require.NotEqual(editedFixture.body, edited)
			editedFixture.setRemote(edited, `"remote-2"`)
			_, err = service.Sync(t.Context(), SyncOptions{Full: true})
			require.NoError(err)
			require.NoError(service.ReconcilePublications(t.Context()))
			after, err := st.ListPersonContactPointsContext(t.Context(), survivor.ID, true)
			require.NoError(err)
			assert.Equal(before, after)
			conflicts, err := service.ListConflicts(t.Context())
			require.NoError(err)
			require.Len(conflicts, 1)
			current, err := st.LoadPersonVCardSnapshotContext(t.Context(), survivor.ID)
			require.NoError(err)
			assert.Equal(snapshot.Fingerprint, current.Fingerprint)
			if merge {
				require.ErrorIs(assertKeepRemoteRejected(t, primary, service, st, survivor.ID, conflicts[0].ID), vcard.ErrResourceOwnershipMismatch)
			}
		})
	}
}

func TestPublishedImportRemoteOwnership(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, before, after string
		local, conflict     bool
		mode                string
	}{
		{"local-scalar", "END:VCARD", "EMAIL:added@example.test\r\nEND:VCARD", false, false, "local-scalar"},
		{"cleared-label", "e2@example.test", "updated@example.test", false, false, "clear"},
		{"active-user-name", "e2@example.test", "updated@example.test", false, false, "user-name"},
		{"inactive-user-name", "END:VCARD", "EMAIL:added@example.test\r\nEND:VCARD", false, true, "inactive-user"},
		{"inactive-user-email", "e2@example.test", "updated@example.test", true, true, "inactive-email"},
		{"inactive-user-phone", "e2@example.test", "updated@example.test", true, true, "inactive-phone"},
		{"name-and-email", "FN:Alice", "FN:Alice Remote", false, false, ""},
		{"inserted-first-name", "FN:Alice", "FN:Alice Remote\r\nFN:Alice", false, false, ""},
		{"local-removal", "EMAIL:local@example.test\r\n", "", true, true, ""},
		{"local-type", "EMAIL:local@example.test", "EMAIL;TYPE=work:local@example.test", true, true, ""},
		{"moved-local-value", "local@example.test", "edited@example.test", true, true, ""},
		{"pref-zero", "EMAIL:e2@example.test", "EMAIL;PREF=0:e2b@example.test", false, true, ""},
		{"legacy-geo", "EMAIL:e2@example.test", "EMAIL:e2b@example.test\r\nGEO:north;west", false, true, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			assert := assert.New(t)
			require := require.New(t)
			initial := publishedImportCard()
			if tc.name == "legacy-geo" {
				initial = bytes.Replace(initial, []byte("VERSION:4.0"), []byte("VERSION:3.0"), 1)
			}
			var fixture *mutationFixture
			var service *Service
			var st *store.Store
			var personID int64
			if tc.mode == "local-scalar" || tc.mode == "inactive-user" {
				fixture = &mutationFixture{}
				server := httptest.NewServer(fixture.handler(t))
				t.Cleanup(server.Close)
				service, st, personID, _ = seededMutationServiceForServer(t, server)
				person, err := st.GetPersonContext(t.Context(), personID)
				require.NoError(err)
				_, err = st.UpdatePersonDisplayNameContext(t.Context(), personID, person.Revision, new("Alice"))
				require.NoError(err)
				if tc.mode == "inactive-user" {
					_, err = st.AddPersonNameContext(t.Context(), personID, store.PersonNameInput{NameKind: store.PersonNameFormatted, Formatted: new("Alice"), OriginalValue: "Alice", Envelope: store.ValueEnvelopeInput{Source: store.ProvenanceUser}})
					require.NoError(err)
				}
				require.NoError(service.PublishPerson(t.Context(), personID))
				if tc.mode == "inactive-user" {
					names, err := st.ListPersonNamesContext(t.Context(), personID, true)
					require.NoError(err)
					require.Len(names, 1)
					require.NoError(st.SupersedePersonNameContext(t.Context(), personID, names[0].Envelope.ID, nil))
				}
			} else {
				fixture, service, st, personID = publishedImportFixture(t, initial)
			}
			if tc.mode == "clear" || tc.mode == "user-name" {
				var label *string
				if tc.mode == "user-name" {
					names, err := st.ListPersonNamesContext(t.Context(), personID, true)
					require.NoError(err)
					require.Len(names, 1)
					require.NoError(st.SupersedePersonNameContext(t.Context(), personID, names[0].Envelope.ID, nil))
					label = new("Alice User")
					_, err = st.AddPersonNameContext(t.Context(), personID, store.PersonNameInput{NameKind: store.PersonNameFormatted, Formatted: label, OriginalValue: *label, Envelope: store.ValueEnvelopeInput{Source: store.ProvenanceUser}})
					require.NoError(err)
				}
				person, err := st.GetPersonContext(t.Context(), personID)
				require.NoError(err)
				_, err = st.UpdatePersonDisplayNameContext(t.Context(), personID, person.Revision, label)
				require.NoError(err)
				require.NoError(service.ReconcilePublications(t.Context()))
			}
			if tc.local {
				kind, value := store.ContactAddressEmail, "local@example.test"
				if tc.mode == "inactive-phone" {
					kind, value = store.ContactAddressPhone, "+12025550123"
				}
				point, err := st.AddPersonContactPointContext(t.Context(), personID, store.PersonContactPointInput{
					AddressKind: kind, OriginalValue: value, Envelope: store.ValueEnvelopeInput{Source: store.ProvenanceUser},
				})
				require.NoError(err)
				require.NoError(service.ReconcilePublications(t.Context()))
				if tc.mode == "inactive-email" || tc.mode == "inactive-phone" {
					require.NoError(st.SupersedePersonContactPointContext(t.Context(), personID, point.Envelope.ID, nil))
				}
			}
			before, err := st.LoadPersonVCardSnapshotContext(t.Context(), personID)
			require.NoError(err)
			puts := fixture.puts
			edited := bytes.Replace(fixture.body, []byte(tc.before), []byte(tc.after), 1)
			if tc.name == "legacy-geo" {
				edited = bytes.Replace(edited, []byte("VERSION:4.0"), []byte("VERSION:3.0"), 1)
			}
			if tc.name == "name-and-email" {
				edited = bytes.Replace(edited, []byte("e2@example.test"), []byte("e2b@example.test"), 1)
			}
			fixture.setRemote(edited, `"remote-2"`)
			if tc.name == "moved-local-value" {
				fixture.mu.Lock()
				fixture.href = "/books/personal/moved.vcf"
				fixture.mu.Unlock()
			}
			for range 2 {
				_, err := service.Sync(t.Context(), SyncOptions{Full: true})
				require.NoError(err)
				require.NoError(service.ReconcilePublications(t.Context()))
				assert.Equal(puts, fixture.puts)
				assert.Equal(edited, fixture.body)
				if tc.name == "legacy-geo" {
					after, err := st.LoadPersonVCardSnapshotContext(t.Context(), personID)
					require.NoError(err)
					assert.Equal(before.Fingerprint, after.Fingerprint)
				}
			}
			conflicts, err := service.ListConflicts(t.Context())
			require.NoError(err)
			if tc.conflict {
				require.Len(conflicts, 1)
				assert.Equal(edited, conflicts[0].RemoteBody)
				err = assertKeepRemoteRejected(t, fixture, service, st, personID, conflicts[0].ID)
				if tc.local || tc.mode == "inactive-user" {
					require.ErrorIs(err, carddavrecord.ErrRemoteProtected)
				} else {
					require.ErrorIs(err, carddavrecord.ErrRemoteInvalid)
				}
				if tc.local {
					require.ErrorIs(err, vcard.ErrResourceOwnershipMismatch)
				}
				if tc.name == "moved-local-value" {
					assert.True(strings.HasSuffix(conflicts[0].Href, "/moved.vcf"))
				}
			} else {
				assert.Empty(conflicts)
				person, err := st.GetPersonContext(t.Context(), personID)
				require.NoError(err)
				switch tc.mode {
				case "clear":
					assert.Nil(person.DisplayName)
				case "user-name":
					assert.Equal(new("Alice User"), person.DisplayName)
					names, err := st.ListPersonNamesContext(t.Context(), personID, true)
					require.NoError(err)
					require.Len(names, 1)
					assert.Equal(store.ProvenanceUser, names[0].Envelope.Source)
				case "local-scalar":
					assert.Equal(new("Alice"), person.DisplayName)
					names, err := st.ListPersonNamesContext(t.Context(), personID, true)
					require.NoError(err)
					assert.Empty(names)
					fixture.setRemote(bytes.Replace(fixture.body, []byte(":Alice\r\n"), []byte(":Alicia\r\n"), 1), `"remote-name"`)
					_, err = service.Sync(t.Context(), SyncOptions{Full: true})
					require.NoError(err)
					person, err = st.GetPersonContext(t.Context(), personID)
					require.NoError(err)
					assert.Equal(new("Alice"), person.DisplayName)
					conflicts, err := service.ListConflicts(t.Context())
					require.NoError(err)
					assert.Empty(conflicts)
				default:
					assert.Equal(new("Alice Remote"), person.DisplayName)
				}
				if tc.name == "name-and-email" {
					fixture.setRemote(bytes.Replace(fixture.body, []byte("FN:Alice Remote"), []byte("FN:"), 1), `"empty-name"`)
					_, err = service.Sync(t.Context(), SyncOptions{Full: true})
					require.NoError(err)
					person, err = st.GetPersonContext(t.Context(), personID)
					require.NoError(err)
					assert.Nil(person.DisplayName)
					fixture.setRemote(bytes.Replace(fixture.body, []byte("FN:\r\n"), []byte("FN:Alice Restored\r\n"), 1), `"restored-name"`)
					_, err = service.Sync(t.Context(), SyncOptions{Full: true})
					require.NoError(err)
					person, err = st.GetPersonContext(t.Context(), personID)
					require.NoError(err)
					assert.Equal(new("Alice Restored"), person.DisplayName)
				}
				if tc.name == "inserted-first-name" {
					for _, label := range []string{"Alice Remote", "Alice Final"} {
						if label == "Alice Final" {
							fixture.setRemote(bytes.Replace(fixture.body, []byte("FN:Alice Remote"), []byte("FN:Alice Final"), 1), `"remote-3"`)
							_, err = service.Sync(t.Context(), SyncOptions{Full: true})
							require.NoError(err)
						}
						names, err := st.ListPersonNamesContext(t.Context(), personID, true)
						require.NoError(err)
						require.Len(names, 1)
						assert.Equal(label, names[0].OriginalValue)
						person, err = st.GetPersonContext(t.Context(), personID)
						require.NoError(err)
						assert.Equal(new(label), person.DisplayName)
					}
				}
			}
		})
	}
}

func TestMalformedPreferenceDoesNotBlockReadableCards(t *testing.T) {
	t.Parallel()
	t.Run("readable cards", func(t *testing.T) {
		assert := assert.New(t)
		require := require.New(t)
		pref := "abc"
		bad := bytes.Replace(conflictCardWithEmail("bad", "Bad Preference", "bad@example.test"), []byte("EMAIL:"), []byte("EMAIL;PREF="+pref+":"), 1)
		good := conflictCardWithEmail("good", "Good", "good@example.test")
		etag := `"one"`
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			writeDAVXML(t, w, syncResponse(cardResponseRaw("/books/personal/bad.vcf", etag, escapedCardData(bad))+cardResponseRaw("/books/personal/good.vcf", etag, escapedCardData(good)), ""))
		}))
		t.Cleanup(server.Close)
		service, st, book := newPullService(t, server, false)
		for range 2 {
			_, err := service.Sync(t.Context(), SyncOptions{Full: true})
			require.NoError(err)
		}
		for _, slug := range []string{"bad", "good"} {
			resource, err := carddavrepo.New(st.Core()).GetResource(t.Context(), book.ID, book.CanonicalURL+slug+".vcf")
			require.NoError(err)
			require.NotNil(resource.PersonID)
			points, err := st.ListPersonContactPointsContext(t.Context(), *resource.PersonID, true)
			require.NoError(err)
			require.Len(points, 1)
			assert.Equal(slug+"@example.test", points[0].OriginalValue)
			if slug == "bad" {
				assert.Equal(bad, resource.RemoteBody)
			}
		}
		bad = bytes.Replace(bad, []byte("PREF=abc"), []byte("PREF=1"), 1)
		good = bytes.Replace(good, []byte("good@example.test"), []byte("updated@example.test"), 1)
		etag = `"corrected"`
		_, err := service.Sync(t.Context(), SyncOptions{Full: true})
		require.NoError(err)
		for _, slug := range []string{"bad", "good"} {
			resource, err := carddavrepo.New(st.Core()).GetResource(t.Context(), book.ID, book.CanonicalURL+slug+".vcf")
			require.NoError(err)
			if slug == "bad" {
				assert.Equal(bad, resource.RemoteBody)
			} else {
				points, err := st.ListPersonContactPointsContext(t.Context(), *resource.PersonID, true)
				require.NoError(err)
				require.Len(points, 1)
				assert.Equal("updated@example.test", points[0].OriginalValue)
			}
		}
	})
}

func TestPublishedImportRetainsPreferenceHashBaseline(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	require := require.New(t)
	body := bytes.Replace(publishedImportCard(), []byte("EMAIL:e2@example.test"), []byte("EMAIL;PREF=01:e2@example.test"), 1)
	fixture, service, st, personID := publishedImportFixture(t, body)
	// This baseline uses the default branch's hash encoding, before upgrading the client.
	_, err := st.DB().Exec(st.Rebind(`UPDATE carddav_resources SET remote_semantic_hash = ? WHERE person_id = ?`), "aa61adcb2928a1453155d10fc2aeba68d7db5db41a7f73b6208441ccb0c53851", personID)
	require.NoError(err)
	_, err = st.AddPersonContactPointContext(t.Context(), personID, store.PersonContactPointInput{
		AddressKind: store.ContactAddressEmail, OriginalValue: "local@example.test", Envelope: store.ValueEnvelopeInput{Source: store.ProvenanceUser},
	})
	require.NoError(err)
	_, err = service.Sync(t.Context(), SyncOptions{Full: true})
	require.NoError(err)
	conflicts, err := service.ListConflicts(t.Context())
	require.NoError(err)
	assert.Empty(conflicts)
	assert.Contains(string(fixture.body), "PREF=01")
}

func TestPhoneURIContactPointImportNormalization(t *testing.T) {
	t.Parallel()
	for _, phone := range []string{
		"+12025550102",
		"tel:+12025550102;ext=42",
		"tel:5550102;phone-context=+1202;ext=42",
		"tel:+12025550102;ext=42;isub=7",
	} {
		t.Run(phone, func(t *testing.T) {
			t.Parallel()
			assert := assert.New(t)
			require := require.New(t)
			card := func(phone string) []byte {
				return []byte("BEGIN:VCARD\r\nVERSION:4.0\r\nUID:first\r\nFN:first\r\nTEL:" + phone + "\r\nEND:VCARD\r\n")
			}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				writeDAVXML(t, w, syncResponse(cardResponseRaw("/books/personal/first.vcf", `"one"`, escapedCardData(card(phone))), ""))
			}))
			t.Cleanup(server.Close)
			service, st, book := newPullService(t, server, false)
			_, err := service.Sync(t.Context(), SyncOptions{Full: true})
			require.NoError(err)
			first, err := carddavrepo.New(st.Core()).GetResource(t.Context(), book.ID, book.CanonicalURL+"first.vcf")
			require.NoError(err)
			require.NotNil(first.PersonID)
			points, err := st.ListPersonContactPointsContext(t.Context(), *first.PersonID, true)
			require.NoError(err)
			require.Len(points, 1)
			assert.Equal("+12025550102", points[0].NormalizedValue)
			if strings.HasPrefix(phone, "tel:") {
				assert.Equal(new(phone), points[0].URI)
			}
		})
	}
}

func TestPhoneURIContactPointMatchingThroughSync(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		local, remote string
		matches       bool
	}{
		{"tel:5550102;phone-context=+1202;ext=42", "tel:+12025550102;ext=42", true},
		{"tel:5550102;phone-context=+1202;ext=42", "TEL:5550102;EXT=42;PHONE-CONTEXT=+1202", true},
		{"tel:+12025550102;ext=42;isub=7", "tel:+12025550102;ISUB=7;EXT=42", true},
		{"tel:+12025550102;ext=42", "tel:+12025550102;ext=43", false},
		{"tel:+12025550102;ext=42", "+12025550102", false},
	} {
		t.Run(tc.local+"/"+tc.remote, func(t *testing.T) {
			t.Parallel()
			card := []byte("BEGIN:VCARD\r\nVERSION:4.0\r\nUID:remote\r\nFN:remote\r\nTEL:" + tc.remote + "\r\nEND:VCARD\r\n")
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				writeDAVXML(t, w, syncResponse(cardResponseRaw("/books/personal/remote.vcf", `"one"`, escapedCardData(card)), ""))
			}))
			t.Cleanup(server.Close)
			service, st, book := newPullService(t, server, false)
			participant, err := st.EnsureParticipant("local@example.test", "Local", "example.test")
			require.NoError(t, err)
			person, _, err := st.CreatePersonFromParticipant(participant)
			require.NoError(t, err)
			_, err = st.AddPersonContactPointContext(t.Context(), person.ID, store.PersonContactPointInput{
				AddressKind: store.ContactAddressPhone, OriginalValue: "+12025550102", URI: &tc.local,
				Envelope: store.ValueEnvelopeInput{Source: store.ProvenanceUser},
			})
			require.NoError(t, err)
			_, err = service.Sync(t.Context(), SyncOptions{Full: true})
			require.NoError(t, err)
			resource, err := carddavrepo.New(st.Core()).GetResource(t.Context(), book.ID, book.CanonicalURL+"remote.vcf")
			require.NoError(t, err)
			require.NotNil(t, resource.PersonID)
			if tc.matches {
				assert.Equal(t, person.ID, *resource.PersonID)
			} else {
				assert.NotEqual(t, person.ID, *resource.PersonID)
			}
		})
	}
}

func assertKeepRemoteRejected(t *testing.T, fixture *mutationFixture, service *Service, st *store.Store, personID, conflictID int64) error {
	t.Helper()
	before, err := st.LoadPersonVCardSnapshotContext(t.Context(), personID)
	require.NoError(t, err)
	publication, err := carddavrepo.New(st.Core()).GetPublication(t.Context(), personID)
	require.NoError(t, err)
	conflict, err := carddavrepo.New(st.Core()).GetConflict(t.Context(), conflictID)
	require.NoError(t, err)
	fixture.mu.Lock()
	fixture.exactGet = true
	puts, body := fixture.puts, append([]byte(nil), fixture.body...)
	fixture.mu.Unlock()
	rejection := service.ResolveConflict(t.Context(), conflictID, ResolutionKeepRemote)
	require.Error(t, rejection)
	require.NotErrorIs(t, rejection, carddavrecord.ErrConflictStale)
	afterPublication, err := carddavrepo.New(st.Core()).GetPublication(t.Context(), personID)
	require.NoError(t, err)
	assert.Equal(t, publication, afterPublication)
	afterConflict, err := carddavrepo.New(st.Core()).GetConflict(t.Context(), conflictID)
	require.NoError(t, err)
	assert.Equal(t, conflict, afterConflict)
	_, err = service.Sync(t.Context(), SyncOptions{Full: true})
	require.NoError(t, err)
	require.NoError(t, service.ReconcilePublications(t.Context()))
	after, err := st.LoadPersonVCardSnapshotContext(t.Context(), personID)
	require.NoError(t, err)
	assert.Equal(t, before.Fingerprint, after.Fingerprint)
	assert.Equal(t, puts, fixture.puts)
	assert.Equal(t, body, fixture.body)
	afterConflict, err = carddavrepo.New(st.Core()).GetConflict(t.Context(), conflictID)
	require.NoError(t, err)
	assert.Equal(t, carddavrecord.ConflictUnresolved, afterConflict.Status)
	assert.Equal(t, conflict.RemoteBody, afterConflict.RemoteBody)
	return rejection
}

func TestKeepLocalTombstoneRefusesUnsavedCardDetailsUntilConfirmedAtRevision(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	fixture := &conflictMutationServer{}
	service, st, book, mapping, conflict := seedLocalTombstoneConflict(t, fixture)

	// Replace the remote card with unsaved details (birthday + note + HOME email label).
	remoteWithDetails := []byte("BEGIN:VCARD\r\n" +
		"VERSION:4.0\r\n" +
		"UID:person\r\n" +
		"FN:Alice Remote\r\n" +
		"EMAIL;TYPE=HOME:alice@example.test\r\n" +
		"BDAY:19850412\r\n" +
		"NOTE:Do not lose\r\n" +
		"END:VCARD\r\n")
	fixture.mu.Lock()
	fixture.body = append([]byte(nil), remoteWithDetails...)
	fixture.etag = `"remote-details-1"`
	fixture.mu.Unlock()
	conflict, err := st.RecordCardDAVConflictContext(ctx, carddavrecord.ConflictCapture{
		AddressBookID: book.ID, Href: mapping.Href,
		ExpectedMappingRevision: conflict.MappingRevision,
		BaseLocalHash:           mapping.LocalHash, LocalHash: mapping.LocalHash,
		BaseRemoteHash: mapping.RemoteSemanticHash, BaseRemoteETag: mapping.RemoteETag,
		RemoteETag: `"remote-details-1"`, RemoteBody: remoteWithDetails,
		LocalTombstone: true,
	})
	require.NoError(t, err)

	view, err := service.GetConflictView(ctx, conflict.ID)
	require.NoError(t, err)
	assert.Equal(t, []string{"birthday", "note", "email label"}, view.UnsavedCardDetails)

	// Unconfirmed keep_local fails closed and leaves the remote card intact.
	var unsavedErr *UnsavedCardDetailsError
	require.ErrorAs(t, service.ResolveConflict(ctx, conflict.ID, ResolutionKeepLocal), &unsavedErr)
	assert.Equal(t, []string{"birthday", "note", "email label"}, unsavedErr.Details)
	assert.Equal(t, 0, fixture.deletes)

	// Confirming without pinning expected_review_revision is also refused.
	require.ErrorIs(t, service.ResolveConflictWithOptions(ctx, conflict.ID, ResolutionKeepLocal, ResolveConflictOptions{
		DiscardUnsavedDetails: true,
	}), ErrCardDAVUnsavedCardDetails)
	assert.Equal(t, 0, fixture.deletes)

	// If the remote card changes before confirmation, the stale revision is rejected.
	updatedRemote := bytes.Replace(remoteWithDetails, []byte("END:VCARD"), []byte("ADR:;;123 Main St;Austin;TX;78701;US\r\nEND:VCARD"), 1)
	fixture.mu.Lock()
	fixture.body = append([]byte(nil), updatedRemote...)
	fixture.etag = `"remote-details-2"`
	fixture.mu.Unlock()
	oldRev := view.ReviewRevision
	require.ErrorIs(t, service.ResolveConflictWithOptions(ctx, conflict.ID, ResolutionKeepLocal, ResolveConflictOptions{
		ExpectedReviewRevision: &oldRev,
		DiscardUnsavedDetails:  true,
	}), carddavrecord.ErrConflictStale)
	assert.Equal(t, 0, fixture.deletes)

	// Fresh view shows the new address detail and confirming at the new revision deletes the card.
	refreshedView, err := service.GetConflictView(ctx, conflict.ID)
	require.NoError(t, err)
	assert.Equal(t, []string{"birthday", "address", "note", "email label"}, refreshedView.UnsavedCardDetails)
	require.Greater(t, refreshedView.ReviewRevision, oldRev)
	require.NoError(t, service.ResolveConflictWithOptions(ctx, conflict.ID, ResolutionKeepLocal, ResolveConflictOptions{
		ExpectedReviewRevision: &refreshedView.ReviewRevision,
		DiscardUnsavedDetails:  true,
	}))
	assert.Equal(t, 1, fixture.deletes)
	assert.Empty(t, fixture.body)
}
