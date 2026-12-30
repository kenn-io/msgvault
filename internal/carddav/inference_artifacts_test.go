package carddav

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/store/carddavrecord"
	"go.kenn.io/msgvault/internal/store/carddavrepo"
)

func TestLegacyPendingCreateRequiresExactApproval(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	fixture := &mutationFixture{putFailures: 1}
	service, st, personID, _ := seededMutationService(t, fixture)
	require.Error(service.PublishPerson(t.Context(), personID))
	_, err := st.DB().Exec(st.Rebind(`UPDATE carddav_publications SET approved_body_sha256=NULL, approved_inference_revision=NULL, approved_mutation_revision=NULL WHERE person_id=?`), personID)
	require.NoError(err)
	require.ErrorIs(service.PublishPerson(t.Context(), personID), store.ErrCardDAVInferenceReviewRequired)
	assert.Equal(1, fixture.puts)
	assert.Equal(1, fixture.gets)
	pending, err := carddavrepo.New(st.Core()).GetPublication(t.Context(), personID)
	require.NoError(err)
	assert.Equal(carddavrecord.MutationCreate, pending.PendingOperation)
}

func TestInferenceMigrationV2RequiresReviewBeforeRetryingPendingCreate(t *testing.T) {
	for _, tc := range []struct {
		name       string
		source     store.Provenance
		kind       store.ContactAddressKind
		value      string
		superseded bool
		wantReview bool
	}{
		{"inferred", store.ProvenanceEnrichment, store.ContactAddressEmail, "alex@example.com", false, true},
		{"superseded", store.ProvenanceEnrichment, store.ContactAddressEmail, "alex@example.com", true, true},
		{"declared", store.ProvenanceUser, store.ContactAddressEmail, "alex@example.com", false, false},
		{"nonrendering", store.ProvenanceEnrichment, store.ContactAddressUsername, "@alice", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require := require.New(t)
			assert := assert.New(t)
			fixture := &mutationFixture{putFailures: 1}
			service, st, personID, _ := seededMutationService(t, fixture)
			contact, err := st.AddPersonContactPointContext(t.Context(), personID, store.PersonContactPointInput{
				AddressKind: tc.kind, OriginalValue: tc.value,
				Envelope: store.ValueEnvelopeInput{Source: tc.source},
			})
			require.NoError(err)
			// v1 did not track inferred contacts, so a failed create captured an
			// automatic approval even though the contact had never been reviewed.
			_, err = st.DB().Exec(st.Rebind(`DELETE FROM person_carddav_inference_state WHERE person_id=?`), personID)
			require.NoError(err)
			require.Error(service.PublishPerson(t.Context(), personID))
			require.Equal(1, fixture.puts)
			pending, err := carddavrepo.New(st.Core()).GetPublication(t.Context(), personID)
			require.NoError(err)
			require.True(pending.HasExactBodyApproval())
			if tc.kind == store.ContactAddressEmail {
				require.Contains(string(pending.OutgoingBody), tc.value)
			}
			if tc.superseded {
				require.NoError(st.SupersedePersonContactPointContext(t.Context(), personID, contact.Envelope.ID, nil))
			}
			_, err = st.DB().Exec(`DELETE FROM applied_migrations WHERE name='carddav_inference_export_state_v2'`)
			require.NoError(err)
			require.NoError(st.InitSchema())

			if tc.wantReview {
				require.ErrorIs(service.PublishPerson(t.Context(), personID), store.ErrCardDAVInferenceReviewRequired)
				assert.Equal(1, fixture.puts)
				preview, err := service.PreviewPublication(t.Context(), personID)
				require.NoError(err)
				assert.Equal(PublicationReviewPending, preview.Kind)
				assert.True(preview.ReviewRequired)
				assert.Equal(string(pending.OutgoingBody), preview.VCard)
				require.NoError(service.PublishReviewedPerson(t.Context(), personID, preview.ApprovalToken))
			} else {
				require.NoError(service.PublishPerson(t.Context(), personID))
			}
			assert.Equal(2, fixture.puts)
			assert.Equal(pending.OutgoingBody, fixture.body)
		})
	}
}

func TestInferredProfileEditsRequireApprovalOnlyWhenRenderingChanges(t *testing.T) {
	for _, kind := range []string{"phone formatting", "unused name original", "unused postal original"} {
		t.Run(kind, func(t *testing.T) {
			require := require.New(t)
			assert := assert.New(t)
			fixture := &mutationFixture{}
			service, st, personID, _ := seededMutationService(t, fixture)

			var originalID int64
			var want string
			var patch store.PersonProfilePatch
			switch kind {
			case "phone formatting":
				want = "TEL:+1 (202) 555-0123\r\n"
				original, err := st.AddPersonContactPointContext(t.Context(), personID, store.PersonContactPointInput{
					AddressKind: store.ContactAddressPhone, OriginalValue: "+12025550123",
					Envelope: store.ValueEnvelopeInput{Source: store.ProvenanceEnrichment},
				})
				require.NoError(err)
				originalID = original.Envelope.ID
				patch.ContactPoints = &store.PersonContactPointPatch{
					Supersede: []int64{originalID},
					Add: []store.PersonContactPointInput{{
						AddressKind: store.ContactAddressPhone, OriginalValue: "+1 (202) 555-0123",
						Envelope: store.ValueEnvelopeInput{Source: store.ProvenanceEnrichment},
					}},
				}
			case "unused name original":
				want = "FN:Alice Example\r\n"
				original, err := st.AddPersonNameContext(t.Context(), personID, store.PersonNameInput{
					NameKind: store.PersonNameFormatted, Formatted: new("Alice Example"), OriginalValue: "source form one",
					Envelope: store.ValueEnvelopeInput{Source: store.ProvenanceEnrichment},
				})
				require.NoError(err)
				originalID = original.Envelope.ID
				patch.Names = &store.PersonNamePatch{
					Supersede: []int64{originalID},
					Add: []store.PersonNameInput{{
						NameKind: store.PersonNameFormatted, Formatted: new("Alice Example"), OriginalValue: "source form two",
						Envelope: store.ValueEnvelopeInput{Source: store.ProvenanceEnrichment},
					}},
				}
			case "unused postal original":
				want = "ADR:;;1 Example Street;;;;\r\n"
				original, err := st.AddPersonAddressContext(t.Context(), personID, store.PersonAddressInput{
					AddressKind: store.PersonAddressPostal, StreetAddress: new("1 Example Street"), OriginalValue: "source form one",
					Envelope: store.ValueEnvelopeInput{Source: store.ProvenanceEnrichment},
				})
				require.NoError(err)
				originalID = original.Envelope.ID
				patch.Addresses = &store.PersonAddressPatch{
					Supersede: []int64{originalID},
					Add: []store.PersonAddressInput{{
						AddressKind: store.PersonAddressPostal, StreetAddress: new("1 Example Street"), OriginalValue: "source form two",
						Envelope: store.ValueEnvelopeInput{Source: store.ProvenanceEnrichment},
					}},
				}
			}

			before, err := service.PreviewPublication(t.Context(), personID)
			require.NoError(err)
			require.True(before.ReviewRequired)
			require.NoError(service.PublishReviewedPerson(t.Context(), personID, before.ApprovalToken))

			person, err := st.GetPersonContext(t.Context(), personID)
			require.NoError(err)
			_, err = st.ApplyPersonProfilePatchContext(t.Context(), personID, person.Revision, patch)
			require.NoError(err)

			after, err := service.PreviewPublication(t.Context(), personID)
			require.NoError(err)
			assert.Contains(after.VCard, want)
			if kind == "phone formatting" {
				assert.True(after.ReviewRequired)
				return
			}
			assert.False(after.ReviewRequired)
			require.NoError(service.PublishPerson(t.Context(), personID))
			view, err := service.PublicationView(t.Context(), personID)
			require.NoError(err)
			assert.False(view.InferenceReviewRequired)
		})
	}
}

func TestUnpublishCancelsAbsentPendingCreate(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	fixture := &mutationFixture{putFailures: 1}
	service, st, personID, book := seededMutationService(t, fixture)
	require.Error(service.PublishPerson(t.Context(), personID))
	require.NoError(service.UnpublishPerson(t.Context(), personID))
	setPublishPolicy(t, service, book.ID, "all")
	_, syncErr := service.Sync(t.Context(), SyncOptions{})
	require.NoError(syncErr)
	assert.Equal(1, fixture.puts)
	assert.Zero(fixture.deletes)
	_, err := carddavrepo.New(st.Core()).GetPublication(t.Context(), personID)
	require.ErrorIs(err, carddavrecord.ErrPublicationNotFound)
}

func TestPendingCreateGroupCollision(t *testing.T) {
	t.Parallel()
	for _, action := range []string{"preview", "cancel"} {
		t.Run(action, func(t *testing.T) {
			t.Parallel()
			require := require.New(t)
			fixture := &mutationFixture{putStatus: http.StatusPreconditionFailed, missingStatus: http.StatusGatewayTimeout}
			service, st, personID, book := seededMutationService(t, fixture)
			require.Error(service.PublishPerson(t.Context(), personID))
			pending, err := carddavrepo.New(st.Core()).GetPublication(t.Context(), personID)
			require.NoError(err)
			require.Equal(carddavrecord.MutationCreate, pending.PendingOperation)
			require.Equal(1, fixture.gets)

			group := []byte("BEGIN:VCARD\r\nVERSION:4.0\r\nUID:person\r\nFN:Family\r\nKIND:group\r\nEND:VCARD\r\n")
			fixture.setRemote(group, `"group"`)
			switch action {
			case "cancel":
				require.NoError(service.UnpublishPersonFromBook(t.Context(), personID, book.ID))
			case "preview":
				_, err = service.PreviewPublication(t.Context(), personID)
				require.ErrorIs(err, ErrGroupCard)
			}
			_, err = carddavrepo.New(st.Core()).GetResource(t.Context(), book.ID, pending.Href)
			require.ErrorIs(err, carddavrecord.ErrResourceNotFound)
			_, err = carddavrepo.New(st.Core()).GetPublication(t.Context(), personID)
			require.ErrorIs(err, carddavrecord.ErrPublicationNotFound)
			require.NoError(service.UnpublishPerson(t.Context(), personID))
			assert.Equal(t, 2, fixture.gets)
			assert.Equal(t, 1, fixture.puts)
			assert.Zero(t, fixture.deletes)
			assert.Equal(t, group, fixture.body)
		})
	}
}

func TestPendingPreviewApprovesImmutableBytesLeavingNewInference(t *testing.T) {
	t.Parallel()
	for _, kind := range []string{"captured", "legacy"} {
		t.Run(kind, func(t *testing.T) {
			t.Parallel()
			require := require.New(t)
			assert := assert.New(t)
			fixture := &mutationFixture{putFailures: 2}
			service, st, personID, _ := seededMutationService(t, fixture)
			appendInferenceReviewNote(t, st, personID, "Previously reviewed detail")
			preview, err := service.PreviewPublication(t.Context(), personID)
			require.NoError(err)
			require.Error(service.PublishReviewedPerson(t.Context(), personID, preview.ApprovalToken))
			pending, err := carddavrepo.New(st.Core()).GetPublication(t.Context(), personID)
			require.NoError(err)
			require.NotNil(pending.ApprovedInferenceRevision)
			approvedRevision := *pending.ApprovedInferenceRevision
			if kind == "legacy" {
				_, err = st.DB().Exec(st.Rebind(`UPDATE carddav_publications SET approved_body_sha256=NULL, approved_inference_revision=NULL, approved_mutation_revision=NULL WHERE person_id=?`), personID)
				require.NoError(err)
				approvedRevision = 0
			}
			preview, err = service.PreviewPublication(t.Context(), personID)
			require.NoError(err)
			assert.Equal(kind == "legacy", preview.ReviewRequired)
			appendInferenceReviewNote(t, st, personID, "Later private detail")
			preview, err = service.PreviewPublication(t.Context(), personID)
			require.NoError(err)
			assert.Equal(PublicationReviewPending, preview.Kind)
			assert.Equal(string(pending.OutgoingBody), preview.VCard)
			assert.NotContains(preview.VCard, "Later private detail")
			assert.True(preview.ReviewRequired)
			require.Error(service.PublishReviewedPerson(t.Context(), personID, preview.ApprovalToken))
			approved, err := carddavrepo.New(st.Core()).GetPublication(t.Context(), personID)
			require.NoError(err)
			require.NotNil(approved.ApprovedInferenceRevision)
			assert.Equal(approvedRevision, *approved.ApprovedInferenceRevision)
			preview, err = service.PreviewPublication(t.Context(), personID)
			require.NoError(err)
			assert.True(preview.ReviewRequired)
			if !st.IsPostgreSQL() {
				databasePath := filepath.Join(t.TempDir(), "pending-restart.db")
				require.NoError(st.BackupDatabase(databasePath))
				reopened, err := store.Open(databasePath)
				require.NoError(err)
				t.Cleanup(func() { _ = reopened.Close() })
				require.NoError(reopened.InitSchema())
				service = NewService(reopened, service.dav().client)
			}
			require.NoError(service.PublishPerson(t.Context(), personID))
			assert.Equal(string(pending.OutgoingBody), string(fixture.body))
			view, err := service.PublicationView(t.Context(), personID)
			require.NoError(err)
			assert.True(view.InferenceReviewRequired)
			require.ErrorIs(service.PublishPerson(t.Context(), personID), store.ErrCardDAVInferenceReviewRequired)
		})
	}
}

func TestKeepLocalRequiresInferenceArtifactApproval(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	fixture := &conflictMutationServer{}
	server := httptest.NewServer(fixture.handler(t))
	t.Cleanup(server.Close)
	service, st, personID, _ := seededMutationServiceForServer(t, server)
	require.NoError(service.PublishPerson(t.Context(), personID))
	appendInferenceReviewNote(t, st, personID, "Extracted local detail")
	fixture.mu.Lock()
	fixture.body = conflictCard("person", "Remote Person")
	fixture.etag = `"remote-other"`
	fixture.force412 = true
	fixture.mu.Unlock()
	preview, err := service.PreviewPublication(t.Context(), personID)
	require.NoError(err)
	var conflictErr *ConflictError
	require.ErrorAs(service.PublishReviewedPerson(t.Context(), personID, preview.ApprovalToken), &conflictErr)
	puts := fixture.puts
	require.ErrorIs(service.ResolveConflict(t.Context(), conflictErr.ID, ResolutionKeepLocal), store.ErrCardDAVInferenceReviewRequired)
	assert.Equal(t, puts, fixture.puts)
}

func TestConflictPublicationPreviewRefreshesWithoutResolving(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	fixture := &conflictMutationServer{}
	server := httptest.NewServer(fixture.handler(t))
	t.Cleanup(server.Close)
	service, st, personID, _ := seededMutationServiceForServer(t, server)
	require.NoError(service.PublishPerson(t.Context(), personID))
	appendInferenceReviewNote(t, st, personID, "First local detail")
	fixture.mu.Lock()
	fixture.body = conflictCard("person", "Remote Person")
	fixture.etag = `"remote-other"`
	fixture.force412 = true
	fixture.mu.Unlock()
	preview, err := service.PreviewPublication(t.Context(), personID)
	require.NoError(err)
	var conflictErr *ConflictError
	require.ErrorAs(service.PublishReviewedPerson(t.Context(), personID, preview.ApprovalToken), &conflictErr)
	appendInferenceReviewNote(t, st, personID, "Second local detail")
	preview, err = service.PreviewPublication(t.Context(), personID)
	require.NoError(err)
	require.Equal(PublicationReviewConflict, preview.Kind)
	assert.Contains(preview.VCard, "Second local detail")
	puts := fixture.puts
	require.NoError(service.PublishReviewedPerson(t.Context(), personID, preview.ApprovalToken))
	assert.Equal(puts, fixture.puts)
	conflict, err := carddavrepo.New(st.Core()).GetConflict(t.Context(), conflictErr.ID)
	require.NoError(err)
	assert.Equal(carddavrecord.ConflictUnresolved, conflict.Status)
	assert.Equal(preview.VCard, string(conflict.LocalBody))
	require.NoError(service.ResolveConflict(t.Context(), conflict.ID, ResolutionKeepLocal))
	assert.Equal(puts+1, fixture.puts)
	assert.Equal(preview.VCard, string(fixture.body))
}

func TestLegacyPendingCanonicalSuccessDoesNotApproveNewInference(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	fixture := &mutationFixture{timeout: true}
	service, st, personID, _ := seededMutationService(t, fixture)
	service.dav().client.requestTimeout = 250 * time.Millisecond //nolint:kennlint // deadlinetest: the fixture withholds the mutation response until expiry to test recovery without replay
	require.Error(service.PublishPerson(t.Context(), personID))
	_, err := st.DB().Exec(st.Rebind(`UPDATE carddav_publications SET approved_body_sha256=NULL, approved_inference_revision=NULL, approved_mutation_revision=NULL WHERE person_id=?`), personID)
	require.NoError(err)
	appendInferenceReviewNote(t, st, personID, "New private detail")
	require.NoError(service.PublishPerson(t.Context(), personID))
	assert.Equal(1, fixture.puts)
	view, err := service.PublicationView(t.Context(), personID)
	require.NoError(err)
	assert.True(view.InferenceReviewRequired)
	pending, err := carddavrepo.New(st.Core()).GetPublication(t.Context(), personID)
	require.NoError(err)
	assert.Empty(pending.PendingOperation)
}

func TestLegacyPendingReviewFlagAndBothRecoveryLoops(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	fixture := &mutationFixture{putFailures: 1}
	service, st, personID, _ := seededMutationService(t, fixture)
	require.Error(service.PublishPerson(t.Context(), personID))
	_, err := st.DB().Exec(st.Rebind(`UPDATE carddav_publications SET approved_body_sha256=NULL, approved_inference_revision=NULL, approved_mutation_revision=NULL WHERE person_id=?`), personID)
	require.NoError(err)
	view, err := service.PublicationView(t.Context(), personID)
	require.NoError(err)
	assert.True(view.InferenceReviewRequired)
	_, err = service.recoverPendingPublications(t.Context())
	require.NoError(err)
	require.NoError(service.ReconcilePublications(t.Context()))
	_, err = service.Sync(t.Context(), SyncOptions{Full: true})
	require.NoError(err)
	assert.Equal(1, fixture.puts)
	pending, err := carddavrepo.New(st.Core()).GetPublication(t.Context(), personID)
	require.NoError(err)
	assert.Equal(carddavrecord.MutationCreate, pending.PendingOperation)
}

func TestPendingRecoveryAndCancellationShareHTTPBarrierAcrossServices(t *testing.T) {
	t.Parallel()
	server := httptest.NewTestServer(t, nil)
	// The in-memory transport accepts any address; use a literal to avoid DNS.
	server.URL = "http://127.0.0.1"
	// PostgreSQL's shared admin connection lives for the whole test process.
	// Create the database outside the bubble so it does not keep it alive.
	service, st, personID, _ := seededMutationServiceForServer(t, server)
	synctest.Test(t, func(t *testing.T) {
		require := require.New(t)
		assert := assert.New(t)
		fixture := &mutationFixture{putFailures: 2}
		entered, resume := make(chan struct{}), make(chan struct{})
		var block atomic.Bool
		handler := fixture.handler(t)
		server.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodGet && block.CompareAndSwap(true, false) {
				close(entered)
				select {
				case <-resume:
				case <-r.Context().Done():
					return
				}
			}
			handler(w, r)
		})
		t.Cleanup(server.Close)
		transport, ok := server.Client().Transport.(*http.Transport)
		require.True(ok)
		service.dav().client.dialContext = transport.DialContext
		second := NewService(st, service.dav().client)
		require.Error(service.PublishPerson(t.Context(), personID))
		block.Store(true)
		recoveryDone := make(chan error, 1)
		go func() { recoveryDone <- service.PublishPerson(t.Context(), personID) }()
		<-entered
		cancelDone := make(chan error, 1)
		go func() { cancelDone <- second.UnpublishPerson(t.Context(), personID) }()
		synctest.Wait()
		select {
		case err := <-cancelDone:
			require.FailNow("cancellation returned while prior replay could still PUT", "%v", err)
		default:
		}
		close(resume)
		require.Error(<-recoveryDone)
		require.NoError(<-cancelDone)
		require.NoError(service.ReconcilePublications(t.Context()))
		fixture.mu.Lock()
		assert.Equal(2, fixture.puts)
		assert.Zero(fixture.deletes)
		fixture.mu.Unlock()
		_, err := carddavrepo.New(st.Core()).GetPublication(t.Context(), personID)
		require.ErrorIs(err, carddavrecord.ErrPublicationNotFound)
	})
}

func TestConflictReviewSupportsTwoSubscribedNonWriteBooks(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	fixtures := map[string]*mutationFixture{
		"/books/personal/": {}, "/books/second/": {},
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		for prefix, fixture := range fixtures {
			if strings.HasPrefix(r.URL.Path, prefix) {
				fixture.handler(t)(w, r)
				return
			}
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	t.Cleanup(server.Close)
	service, st, personID, first := seededMutationServiceForServer(t, server)
	allowed := true
	account, books, err := st.ReplaceCardDAVDiscoveryContext(t.Context(), store.CardDAVDiscoveryInput{
		BaseURL: server.URL, Username: "alice", PrincipalURL: server.URL + "/principal/", HomeURL: server.URL + "/books/",
		Books: []store.CardDAVDiscoveredBook{{CanonicalURL: first.CanonicalURL, DisplayName: "Personal", CanCreate: &allowed}, {CanonicalURL: server.URL + "/books/second/", DisplayName: "Second", CanCreate: &allowed}},
	})
	require.NoError(err)
	require.Len(books, 2)
	for _, book := range books {
		require.NoError(st.SetCardDAVBookRolesContext(t.Context(), book.ID, store.CardDAVBookRoles{IsSubscribed: true}, nil))
	}
	books, err = carddavrepo.New(st.Core()).ListAddressBooks(t.Context(), carddavrecord.AllAccounts)
	require.NoError(err)
	for _, book := range books {
		body := []byte("BEGIN:VCARD\r\nVERSION:3.0\r\nUID:person\r\nFN:Shared Person\r\nEND:VCARD\r\n")
		hash, err := SemanticHash(body)
		require.NoError(err)
		_, err = st.ApplyCardDAVSyncPlanContext(t.Context(), carddavrecord.SyncPlan{AddressBookID: book.ID, ConnectionGeneration: account.ConnectionGeneration, SyncRevision: book.SyncRevision, Upserts: []carddavrecord.RemoteResource{{Href: book.CanonicalURL + "shared.vcf", RemoteUID: "person", RemoteETag: `"base"`, RemoteBody: body, SemanticHash: hash}}})
		require.NoError(err)
		mapping, err := carddavrepo.New(st.Core()).GetResource(t.Context(), book.ID, book.CanonicalURL+"shared.vcf")
		require.NoError(err)
		require.Equal(&personID, mapping.PersonID)
	}
	appendInferenceReviewNote(t, st, personID, "Shared inferred detail")
	books, err = carddavrepo.New(st.Core()).ListAddressBooks(t.Context(), carddavrecord.AllAccounts)
	require.NoError(err)
	var previews []*PublicationPreview
	for _, book := range books {
		mapping, err := carddavrepo.New(st.Core()).GetResource(t.Context(), book.ID, book.CanonicalURL+"shared.vcf")
		require.NoError(err)
		body := bytes.Replace(mapping.RemoteBody, []byte("Shared Person"), []byte("Remote Person"), 1)
		hash, err := SemanticHash(body)
		require.NoError(err)
		remote := carddavrecord.RemoteResource{Href: mapping.Href, RemoteUID: "person", RemoteETag: `"changed"`, RemoteBody: body, SemanticHash: hash}
		capture, needed, err := service.prepareMappingConflict(t.Context(), book, *mapping, &remote, false)
		require.NoError(err)
		require.True(needed)
		conflict, err := st.RecordCardDAVConflictContext(t.Context(), capture)
		require.NoError(err)
		fixture := fixtures[strings.TrimPrefix(book.CanonicalURL, server.URL)]
		fixture.body, fixture.etag = body, remote.RemoteETag
		preview, err := service.PreviewConflictPublication(t.Context(), conflict.ID)
		require.NoError(err)
		assert.Equal(book.ID, preview.AddressBook.ID)
		assert.Equal(personID, preview.PersonID)
		require.NoError(service.ApproveConflictPublication(t.Context(), conflict.ID, preview.ApprovalToken))
		previews = append(previews, preview)
	}
	// Both independent artifacts are approved before either publication exists.
	for _, preview := range previews {
		require.NoError(service.ResolveConflict(t.Context(), *preview.ConflictID, ResolutionKeepLocal))
		conflict, err := carddavrepo.New(st.Core()).GetConflict(t.Context(), *preview.ConflictID)
		require.NoError(err)
		assert.Equal(carddavrecord.ConflictResolved, conflict.Status)
		fixture := fixtures["/books/personal/"]
		if preview.AddressBook.ID != first.ID {
			fixture = fixtures["/books/second/"]
		}
		assert.Equal(1, fixture.puts)
		assert.Equal(preview.VCard, string(fixture.body))
	}
	_, err = carddavrepo.New(st.Core()).GetPublication(t.Context(), personID)
	require.ErrorIs(err, carddavrecord.ErrPublicationNotFound, "standalone conflicts must not enroll ordinary publication")
	require.NoError(service.ReconcilePublications(t.Context()))
	_, err = service.Sync(t.Context(), SyncOptions{Full: true})
	require.NoError(err)
}

func TestPendingCreateCollisionWithNewInferenceRemainsReviewable(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	fixture := &mutationFixture{putFailures: 1}
	service, st, personID, _ := seededMutationService(t, fixture)
	require.Error(service.PublishPerson(t.Context(), personID))
	appendInferenceReviewNote(t, st, personID, "New local inference")
	fixture.body = conflictCard("other", "Remote collision")
	fixture.etag = `"collision"`
	var conflictErr *ConflictError
	require.ErrorAs(service.PublishPerson(t.Context(), personID), &conflictErr)
	assert.Equal(1, fixture.puts)
	preview, err := service.PreviewConflictPublication(t.Context(), conflictErr.ID)
	require.NoError(err)
	assert.Contains(preview.VCard, "New local inference")
	require.NoError(service.ApproveConflictPublication(t.Context(), conflictErr.ID, preview.ApprovalToken))
	assert.Equal(1, fixture.puts)
}

func TestPendingApprovalUsesCanonicalGETBeforeStaleToken(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	fixture := &mutationFixture{putFailures: 1}
	service, st, personID, _ := seededMutationService(t, fixture)
	require.Error(service.PublishPerson(t.Context(), personID))
	preview, err := service.PreviewPublication(t.Context(), personID)
	require.NoError(err)
	appendInferenceReviewNote(t, st, personID, "Changed after preview")
	gets := fixture.gets
	require.ErrorIs(service.PublishReviewedPerson(t.Context(), personID, preview.ApprovalToken), store.ErrCardDAVReviewStale)
	assert.Equal(gets+1, fixture.gets)
	assert.Equal(1, fixture.puts)
}

func TestConflictKeepRemoteDoesNotGrantArtifactInferenceApproval(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	fixture := &conflictMutationServer{}
	server := httptest.NewServer(fixture.handler(t))
	t.Cleanup(server.Close)
	service, st, personID, _ := seededMutationServiceForServer(t, server)
	require.NoError(service.PublishPerson(t.Context(), personID))
	addProjectedEmail(t, st, personID)
	fixture.body = bytes.Replace(fixture.body, []byte("END:VCARD"), []byte("X-REMOTE:changed\r\nEND:VCARD"), 1)
	fixture.etag = `"changed"`
	fixture.force412 = true
	var conflictErr *ConflictError
	require.ErrorAs(service.PublishPerson(t.Context(), personID), &conflictErr)
	appendInferenceReviewNote(t, st, personID, "Unpublished inferred note")
	preview, err := service.PreviewConflictPublication(t.Context(), conflictErr.ID)
	require.NoError(err)
	require.NoError(service.ApproveConflictPublication(t.Context(), conflictErr.ID, preview.ApprovalToken))
	before, err := st.LoadCardDAVPublicationReviewSourceContext(t.Context(), personID)
	require.NoError(err)
	puts := fixture.puts
	require.NoError(service.ResolveConflict(t.Context(), conflictErr.ID, ResolutionKeepRemote))
	assert.Equal(puts, fixture.puts)
	after, err := st.LoadCardDAVPublicationReviewSourceContext(t.Context(), personID)
	require.NoError(err)
	assert.Equal(before.Inference.ApprovedRevision, after.Inference.ApprovedRevision)
	require.ErrorIs(service.PublishPerson(t.Context(), personID), store.ErrCardDAVInferenceReviewRequired)
	conflict, err := carddavrepo.New(st.Core()).GetConflict(t.Context(), conflictErr.ID)
	require.NoError(err)
	assert.Nil(conflict.ApprovedConflictRevision)
	assert.Nil(conflict.ApprovedLocalBodySHA256)
	assert.Empty(conflict.LocalEnvelopeMetadata)
}

func TestCancelAbsentPendingCreateAfterPullMaterializedMapping(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	fixture := &mutationFixture{timeout: true}
	service, st, personID, book := seededMutationService(t, fixture)
	service.dav().client.requestTimeout = 250 * time.Millisecond //nolint:kennlint // deadlinetest: the fixture withholds the mutation response until expiry to test recovery without replay
	require.Error(service.PublishPerson(t.Context(), personID))
	pending, err := carddavrepo.New(st.Core()).GetPublication(t.Context(), personID)
	require.NoError(err)
	remote, absent, err := service.fetchCanonical(t.Context(), pending.Href)
	require.NoError(err)
	require.False(absent)
	account, err := carddavrepo.New(st.Core()).GetAccountByID(t.Context(), carddavrecord.DefaultAccountID)
	require.NoError(err)
	_, err = st.ApplyCardDAVSyncPlanContext(t.Context(), carddavrecord.SyncPlan{AddressBookID: book.ID, ConnectionGeneration: account.ConnectionGeneration, SyncRevision: book.SyncRevision, Upserts: []carddavrecord.RemoteResource{remote}})
	require.NoError(err)
	mapping, err := carddavrepo.New(st.Core()).GetResource(t.Context(), book.ID, pending.Href)
	require.NoError(err)
	require.Equal(&personID, mapping.PersonID)
	fixture.body = nil
	require.NoError(service.UnpublishPerson(t.Context(), personID))
	assert.Zero(fixture.deletes)
	assert.Equal(1, fixture.puts)
	_, err = carddavrepo.New(st.Core()).GetPublication(t.Context(), personID)
	require.ErrorIs(err, carddavrecord.ErrPublicationNotFound)
	_, err = carddavrepo.New(st.Core()).GetResource(t.Context(), book.ID, pending.Href)
	require.ErrorIs(err, carddavrecord.ErrResourceNotFound)
}

func TestApprovedConflictRemoteChangeRequiresRefreshBeforeResolution(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	fixture := &conflictMutationServer{}
	server := httptest.NewServer(fixture.handler(t))
	t.Cleanup(server.Close)
	service, st, personID, _ := seededMutationServiceForServer(t, server)
	require.NoError(service.PublishPerson(t.Context(), personID))
	addProjectedEmail(t, st, personID)
	fixture.body = conflictCard("person", "Remote Person")
	fixture.etag = `"changed"`
	fixture.force412 = true
	var conflictErr *ConflictError
	require.ErrorAs(service.PublishPerson(t.Context(), personID), &conflictErr)
	appendInferenceReviewNote(t, st, personID, "Inferred note")
	preview, err := service.PreviewConflictPublication(t.Context(), conflictErr.ID)
	require.NoError(err)
	require.NoError(service.ApproveConflictPublication(t.Context(), conflictErr.ID, preview.ApprovalToken))
	approved, err := carddavrepo.New(st.Core()).GetConflict(t.Context(), conflictErr.ID)
	require.NoError(err)
	require.NotNil(approved.ApprovedConflictRevision)
	_, err = service.Sync(t.Context(), SyncOptions{Full: true})
	require.NoError(err)
	unchanged, err := carddavrepo.New(st.Core()).GetConflict(t.Context(), conflictErr.ID)
	require.NoError(err)
	assert.Equal(approved, unchanged)
	fixture.body = conflictCard("person", "Newest Remote Person")
	fixture.etag = `"newest"`
	puts := fixture.puts
	require.ErrorIs(service.ResolveConflict(t.Context(), conflictErr.ID, ResolutionKeepLocal), store.ErrCardDAVReviewStale)
	assert.Equal(puts, fixture.puts)
	refreshed, err := carddavrepo.New(st.Core()).GetConflict(t.Context(), conflictErr.ID)
	require.NoError(err)
	assert.Equal(fixture.etag, refreshed.RemoteETag)
	assert.Nil(refreshed.ApprovedConflictRevision)
	preview, err = service.PreviewConflictPublication(t.Context(), conflictErr.ID)
	require.NoError(err)
	require.NoError(service.ApproveConflictPublication(t.Context(), conflictErr.ID, preview.ApprovalToken))
	require.NoError(service.ResolveConflict(t.Context(), conflictErr.ID, ResolutionKeepLocal))
	assert.Equal(puts+1, fixture.puts)
}

func TestConflictUnpublishClearsInferenceApprovalScope(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	fixture := &conflictMutationServer{}
	server := httptest.NewServer(fixture.handler(t))
	t.Cleanup(server.Close)
	service, st, personID, _ := seededMutationServiceForServer(t, server)
	appendInferenceReviewNote(t, st, personID, "Approved local note")
	preview, err := service.PreviewPublication(t.Context(), personID)
	require.NoError(err)
	require.NoError(service.PublishReviewedPerson(t.Context(), personID, preview.ApprovalToken))
	fixture.body = conflictCard("person", "Remote Person")
	fixture.etag = `"changed"`
	fixture.delete412 = true
	var conflictErr *ConflictError
	require.ErrorAs(service.UnpublishPerson(t.Context(), personID), &conflictErr)
	require.NoError(service.ResolveConflict(t.Context(), conflictErr.ID, ResolutionKeepLocal))
	_, err = st.GetPersonContext(t.Context(), personID)
	require.NoError(err)
	source, err := st.LoadCardDAVPublicationReviewSourceContext(t.Context(), personID)
	require.NoError(err)
	assert.Nil(source.Inference.ApprovedAddressBookID)
	assert.Nil(source.Inference.ApprovedConnectionGeneration)
	assert.Zero(source.Inference.ApprovedRevision)
	require.ErrorIs(service.PublishPerson(t.Context(), personID), store.ErrCardDAVInferenceReviewRequired)
}

func TestPublicationReviewStaysStaleWhenTargetIsRemoved(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	fixture := &mutationFixture{}
	service, st, personID, book := seededMutationService(t, fixture)
	appendInferenceReviewNote(t, st, personID, "Reviewed candidate")
	preview, err := service.PreviewPublication(t.Context(), personID)
	require.NoError(err)
	require.NoError(st.SetCardDAVBookRolesContext(t.Context(), book.ID, store.CardDAVBookRoles{}, nil))
	require.ErrorIs(service.PublishReviewedPerson(t.Context(), personID, preview.ApprovalToken), store.ErrCardDAVReviewStale)
	assert.Zero(t, fixture.puts)
}
