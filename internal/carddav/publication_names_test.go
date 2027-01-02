package carddav

import (
	"bytes"
	"net/http/httptest"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/store/carddavrecord"
	"go.kenn.io/msgvault/internal/store/carddavrepo"
	"go.kenn.io/msgvault/internal/vcard"
)

func publicationFullNames(tb testing.TB, body []byte) []string {
	tb.Helper()
	envelope, err := vcard.ParseResourceEnvelope(body)
	require.NoError(tb, err)
	var names []string
	for _, occurrence := range envelope.PropertyTree {
		if strings.EqualFold(occurrence.Property.Name, "FN") {
			value, err := vcard.PropertyValue(envelope.RenderMetadata.StoredVersion, occurrence.Property)
			require.NoError(tb, err)
			names = append(names, value)
		}
	}
	return names
}

func TestPublicationDisplayNameRenameUploadsOnce(t *testing.T) {
	t.Parallel()
	for _, promoted := range []bool{false, true} {
		t.Run(map[bool]string{false: "local", true: "promoted"}[promoted], func(t *testing.T) {
			t.Parallel()
			assert := assert.New(t)
			require := require.New(t)
			fixture := &mutationFixture{}
			service, st, personID, book := seededMutationService(t, fixture)
			if promoted {
				participantID, err := st.EnsureParticipant("promotion@example.com", "Initial Example", "example.com")
				require.NoError(err)
				person, _, err := st.CreatePersonFromParticipant(participantID)
				require.NoError(err)
				personID = person.ID
			}
			require.NoError(service.PublishPerson(t.Context(), personID))
			person, err := st.GetPersonContext(t.Context(), personID)
			require.NoError(err)
			_, err = st.UpdatePersonDisplayNameContext(t.Context(), personID, person.Revision, new("New Example"))
			require.NoError(err)
			require.NoError(service.ReconcilePublications(t.Context()))
			assert.Equal([]string{"New Example"}, publicationFullNames(t, fixture.body))
			assert.Equal(2, fixture.puts)
			resource, err := carddavrepo.New(st.Core()).GetResourceForPerson(t.Context(), book.ID, personID)
			require.NoError(err)
			assert.True(resource.LocallyPublished)
			envelope, err := st.GetVCardResourceEnvelopeContext(t.Context(), "carddav:"+strconv.FormatInt(book.ID, 10), resource.Href)
			require.NoError(err)
			assert.Equal([]string{"New Example"}, publicationFullNames(t, envelope.StoredBody))
			assert.Contains(string(envelope.StoredBody), person.VCardUID)
			assert.True(hasScalarNameMapping(envelope.NativeMappings, personID))
			require.NoError(service.ReconcilePublications(t.Context()))
			assert.Equal(2, fixture.puts)
		})
	}
}

func hasScalarNameMapping(mappings []vcard.NativeMapping, personID int64) bool {
	for _, mapping := range mappings {
		if mapping.Table == "persons" && mapping.RowID == personID && mapping.Field == "display_name" {
			return true
		}
	}
	return false
}

func TestPublicationTypedNameReplacesDisplayFallback(t *testing.T) {
	t.Parallel()
	for _, publishFirst := range []bool{false, true} {
		t.Run(map[bool]string{false: "initial", true: "replacement"}[publishFirst], func(t *testing.T) {
			t.Parallel()
			assert := assert.New(t)
			require := require.New(t)
			fixture := &mutationFixture{}
			service, st, personID, _ := seededMutationService(t, fixture)
			if publishFirst {
				require.NoError(service.PublishPerson(t.Context(), personID))
			}
			_, err := st.AddPersonNameContext(t.Context(), personID, store.PersonNameInput{
				NameKind: store.PersonNameFormatted, Formatted: new("Typed Example"),
				Envelope: store.ValueEnvelopeInput{Source: store.ProvenanceUser},
			})
			require.NoError(err)
			require.NoError(service.PublishPerson(t.Context(), personID))
			assert.Equal([]string{"Typed Example"}, publicationFullNames(t, fixture.body))
			puts := fixture.puts
			require.NoError(service.ReconcilePublications(t.Context()))
			assert.Equal(puts, fixture.puts)
		})
	}
}

func FuzzPublicationDisplayNameReplacement(f *testing.F) {
	f.Add("Initial Example", "New Example")
	f.Add("Comma, Semicolon;", "Back\\slash\nNewline")
	f.Add("Renée Example", "例 Example")
	f.Fuzz(func(t *testing.T, initial, renamed string) {
		assert := assert.New(t)
		require := require.New(t)
		for _, name := range []string{initial, renamed} {
			if len(name) > 2048 || !utf8.ValidString(name) || strings.TrimSpace(name) == "" || strings.ContainsAny(name, "\x00\r") {
				t.Skip()
			}
		}
		origin, err := url.Parse("https://contacts.example")
		require.NoError(err)
		service := &Service{remote: &davRemote{client: &Client{origin: originURL(origin)}}}
		person := store.Person{ID: 1, VCardUID: "person", DisplayName: &initial}
		snapshot := &store.PersonVCardSnapshot{Profile: store.PersonProfile{Person: person}}
		source := &store.CardDAVPublicationReviewSource{
			Person: person, Snapshot: snapshot,
			Book: carddavrecord.AddressBook{ID: 1, CanonicalURL: "https://contacts.example/books/personal/", SupportedVCardVersions: []string{"4.0"}},
		}
		first, err := service.preparePublicationEnvelope(source)
		require.NoError(err)
		assert.Equal([]string{initial}, publicationFullNames(t, first.StoredBody))
		snapshot.Profile.Person.DisplayName, source.Person.DisplayName = &renamed, &renamed
		source.Resource = &carddavrecord.Resource{Governance: carddavrecord.GovernanceLocal}
		source.Envelope = &store.VCardResourceEnvelopeRecord{ResourceEnvelope: first}
		second, err := service.preparePublicationEnvelope(source)
		require.NoError(err)
		assert.Equal([]string{renamed}, publicationFullNames(t, second.StoredBody))
		source.Envelope.ResourceEnvelope = second
		again, err := service.preparePublicationEnvelope(source)
		require.NoError(err)
		assert.Equal(second.StoredBody, again.StoredBody)
	})
}

func TestPublicationAcceptsRemoteOnlyNameWithoutEcho(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	require := require.New(t)
	fixture := &mutationFixture{reportCurrent: true}
	service, st, personID, _ := seededMutationService(t, fixture)
	require.NoError(service.PublishPerson(t.Context(), personID))
	fixture.body = bytes.Replace(fixture.body, []byte("Alice Example"), []byte("Remote Example"), 1)
	fixture.etag = `"remote-edit"`
	_, err := service.Sync(t.Context(), SyncOptions{Full: true})
	require.NoError(err)
	assert.Equal([]string{"Remote Example"}, publicationFullNames(t, fixture.body))
	names, err := st.ListPersonNamesContext(t.Context(), personID, true)
	require.NoError(err)
	require.Len(names, 1)
	assert.Equal(store.ProvenanceCardDAVImport, names[0].Envelope.Source)
	assert.Equal(new("Remote Example"), names[0].Formatted)
	require.NoError(service.ReconcilePublications(t.Context()))
	assert.Equal(1, fixture.puts)
}

func TestPublicationNameConflictResolutionDoesNotReplay(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		choice ResolutionChoice
		remote string
		want   string
	}{
		{name: "keep-local", choice: ResolutionKeepLocal, remote: "Remote Example", want: "Local Example"},
		{name: "keep-remote", choice: ResolutionKeepRemote, remote: "Remote Example", want: "Remote Example"},
		{name: "keep-remote-retained-fn", choice: ResolutionKeepRemote, remote: "Alice Example", want: "Alice Example"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			assert := assert.New(t)
			require := require.New(t)
			fixture := &conflictMutationServer{}
			server := httptest.NewServer(fixture.handler(t))
			t.Cleanup(server.Close)
			service, st, personID, _ := seededMutationServiceForServer(t, server)
			require.NoError(service.PublishPerson(t.Context(), personID))
			person, err := st.GetPersonContext(t.Context(), personID)
			require.NoError(err)
			_, err = st.UpdatePersonDisplayNameContext(t.Context(), personID, person.Revision, new("Local Example"))
			require.NoError(err)
			fixture.body = bytes.Replace(fixture.body, []byte("Alice Example"), []byte(tc.remote), 1)
			fixture.body = bytes.Replace(fixture.body, []byte("END:VCARD"), []byte("NOTE:Remote edit\r\nEND:VCARD"), 1)
			fixture.etag, fixture.force412 = `"remote-edit"`, true
			var conflict *ConflictError
			require.ErrorAs(service.PublishPerson(t.Context(), personID), &conflict)
			require.NoError(service.ResolveConflict(t.Context(), conflict.ID, tc.choice))
			assert.Equal([]string{tc.want}, publicationFullNames(t, fixture.body))
			puts := fixture.puts
			require.NoError(service.ReconcilePublications(t.Context()))
			assert.Equal(puts, fixture.puts)
			assert.Equal([]string{tc.want}, publicationFullNames(t, fixture.body))
			if tc.choice == ResolutionKeepRemote {
				person, err = st.GetPersonContext(t.Context(), personID)
				require.NoError(err)
				assert.Equal(new("Local Example"), person.DisplayName, "keep the existing scalar-label ownership policy")
				_, err = st.UpdatePersonDisplayNameContext(t.Context(), personID, person.Revision, new("Later label"))
				require.NoError(err)
				require.NoError(service.ReconcilePublications(t.Context()))
				assert.Equal(puts, fixture.puts, "the accepted typed name takes priority over later label edits")
			}
		})
	}
}

func TestPublicationKeepRemoteStillProtectsTypedName(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	require := require.New(t)
	fixture := &conflictMutationServer{}
	server := httptest.NewServer(fixture.handler(t))
	t.Cleanup(server.Close)
	service, st, personID, _ := seededMutationServiceForServer(t, server)
	_, err := st.AddPersonNameContext(t.Context(), personID, store.PersonNameInput{
		NameKind: store.PersonNameFormatted, Formatted: new("Typed Example"),
		Envelope: store.ValueEnvelopeInput{Source: store.ProvenanceUser},
	})
	require.NoError(err)
	require.NoError(service.PublishPerson(t.Context(), personID))
	fixture.body = bytes.Replace(fixture.body, []byte("Typed Example"), []byte("Remote Example"), 1)
	fixture.etag, fixture.delete412 = `"remote-edit"`, true
	var conflict *ConflictError
	require.ErrorAs(service.UnpublishPerson(t.Context(), personID), &conflict)
	require.ErrorIs(service.ResolveConflict(t.Context(), conflict.ID, ResolutionKeepRemote), carddavrecord.ErrRemoteProtected)
	retained, err := carddavrepo.New(st.Core()).GetConflict(t.Context(), conflict.ID)
	require.NoError(err)
	assert.Equal(carddavrecord.ConflictUnresolved, retained.Status)
}

func TestPublicationKeepRemoteDoesNotReplayRenameOverGeneratedFullName(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	require := require.New(t)
	fixture := &conflictMutationServer{}
	server := httptest.NewServer(fixture.handler(t))
	t.Cleanup(server.Close)
	service, st, personID, _ := seededMutationServiceForServer(t, server)
	person, err := st.GetPersonContext(t.Context(), personID)
	require.NoError(err)
	_, err = st.UpdatePersonDisplayNameContext(t.Context(), personID, person.Revision, nil)
	require.NoError(err)
	require.NoError(service.PublishPerson(t.Context(), personID))
	acceptedName := publicationFullNames(t, fixture.body)
	require.Equal([]string{"Unnamed Contact"}, acceptedName)

	person, err = st.GetPersonContext(t.Context(), personID)
	require.NoError(err)
	_, err = st.UpdatePersonDisplayNameContext(t.Context(), personID, person.Revision, new("Local Example"))
	require.NoError(err)
	fixture.body = bytes.Replace(fixture.body, []byte("END:VCARD"), []byte("NOTE:Remote edit\r\nEND:VCARD"), 1)
	fixture.etag, fixture.force412 = `"remote-edit"`, true
	var conflict *ConflictError
	require.ErrorAs(service.PublishPerson(t.Context(), personID), &conflict)
	require.NoError(service.ResolveConflict(t.Context(), conflict.ID, ResolutionKeepRemote))

	names, err := st.ListPersonNamesContext(t.Context(), personID, true)
	require.NoError(err)
	require.Len(names, 1)
	assert.Equal(store.ProvenanceCardDAVImport, names[0].Envelope.Source)
	assert.Equal(new("Unnamed Contact"), names[0].Formatted)
	puts := fixture.puts
	require.NoError(service.ReconcilePublications(t.Context()))
	assert.Equal(puts, fixture.puts)
	assert.Equal(acceptedName, publicationFullNames(t, fixture.body))
}

func TestPublicationKeepRemoteDoesNotReplayRenameWhenGeneratedFullNameIsCleared(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		remove bool
	}{
		{name: "blank"},
		{name: "removed", remove: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			assert := assert.New(t)
			require := require.New(t)
			fixture := &conflictMutationServer{}
			server := httptest.NewServer(fixture.handler(t))
			t.Cleanup(server.Close)
			service, st, personID, _ := seededMutationServiceForServer(t, server)
			person, err := st.GetPersonContext(t.Context(), personID)
			require.NoError(err)
			_, err = st.UpdatePersonDisplayNameContext(t.Context(), personID, person.Revision, nil)
			require.NoError(err)
			require.NoError(service.PublishPerson(t.Context(), personID))
			assert.Equal([]string{"Unnamed Contact"}, publicationFullNames(t, fixture.body))

			person, err = st.GetPersonContext(t.Context(), personID)
			require.NoError(err)
			_, err = st.UpdatePersonDisplayNameContext(t.Context(), personID, person.Revision, new("Local Example"))
			require.NoError(err)
			if tc.remove {
				fixture.body = bytes.Replace(fixture.body, []byte("FN:Unnamed Contact\r\n"), nil, 1)
			} else {
				fixture.body = bytes.Replace(fixture.body, []byte("FN:Unnamed Contact"), []byte("FN: \r\n"), 1)
			}
			fixture.body = bytes.Replace(fixture.body, []byte("END:VCARD"), []byte("NOTE:Remote edit\r\nEND:VCARD"), 1)
			fixture.etag, fixture.force412 = `"remote-edit"`, true
			var conflict *ConflictError
			require.ErrorAs(service.PublishPerson(t.Context(), personID), &conflict)
			require.NoError(service.ResolveConflict(t.Context(), conflict.ID, ResolutionKeepRemote))

			person, err = st.GetPersonContext(t.Context(), personID)
			require.NoError(err)
			assert.Nil(person.DisplayName)
			assert.NotContains(publicationFullNames(t, fixture.body), "Local Example")

			require.NoError(service.ReconcilePublications(t.Context()))
			assert.NotContains(publicationFullNames(t, fixture.body), "Local Example")
			puts := fixture.puts
			require.NoError(service.ReconcilePublications(t.Context()))
			assert.Equal(puts, fixture.puts)
		})
	}
}

// changeRemoteStructuredName changes N the way a contacts app does when it
// changes the name of the published Alice Example.
func changeRemoteStructuredName(t *testing.T, body []byte, name string) []byte {
	t.Helper()
	published := []byte("\r\nN:;Alice Example;;;\r\n")
	require.Contains(t, string(body), string(published))
	return bytes.Replace(body, published, []byte("\r\n"+name+"\r\n"), 1)
}

func TestPublicationKeepRemoteDoesNotRestoreClearedScalarFullName(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		remove bool
	}{
		{name: "blank"},
		{name: "removed", remove: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			assert := assert.New(t)
			require := require.New(t)
			fixture := &conflictMutationServer{}
			server := httptest.NewServer(fixture.handler(t))
			t.Cleanup(server.Close)
			service, st, personID, _ := seededMutationServiceForServer(t, server)
			require.NoError(service.PublishPerson(t.Context(), personID))
			person, err := st.GetPersonContext(t.Context(), personID)
			require.NoError(err)
			_, err = st.UpdatePersonDisplayNameContext(t.Context(), personID, person.Revision, new("Local Example"))
			require.NoError(err)
			fixture.body = changeRemoteStructuredName(t, fixture.body, "N:;;;;")
			if tc.remove {
				fixture.body = bytes.Replace(fixture.body, []byte("FN:Alice Example\r\n"), nil, 1)
			} else {
				fixture.body = bytes.Replace(fixture.body, []byte("FN:Alice Example"), []byte("FN: \r\n"), 1)
			}
			fixture.body = bytes.Replace(fixture.body, []byte("END:VCARD"), []byte("NOTE:Remote edit\r\nEND:VCARD"), 1)
			fixture.etag, fixture.force412 = `"remote-edit"`, true
			var conflict *ConflictError
			require.ErrorAs(service.PublishPerson(t.Context(), personID), &conflict)
			require.NoError(service.ResolveConflict(t.Context(), conflict.ID, ResolutionKeepRemote))
			person, err = st.GetPersonContext(t.Context(), personID)
			require.NoError(err)
			assert.Nil(person.DisplayName)
			assert.NotContains(publicationFullNames(t, fixture.body), "Local Example")

			require.NoError(service.ReconcilePublications(t.Context()))
			assert.NotContains(publicationFullNames(t, fixture.body), "Local Example")
			puts := fixture.puts
			require.NoError(service.ReconcilePublications(t.Context()))
			assert.Equal(puts, fixture.puts)
		})
	}
}

func TestPublicationRemoteFullNameRemovalRequiresConflict(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name        string
		structured  string
		replacement string
		want        *string
	}{
		{name: "structured", structured: "N:Diaz;Ann", want: new("Ann Diaz")},
		{name: "blank", structured: "N:;;;;", replacement: "FN: \r\n"},
		{name: "removed", structured: "N:;;;;"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			assert := assert.New(t)
			require := require.New(t)
			fixture := &conflictMutationServer{}
			server := httptest.NewServer(fixture.handler(t))
			t.Cleanup(server.Close)
			service, st, personID, book := seededMutationServiceForServer(t, server)
			require.NoError(service.PublishPerson(t.Context(), personID))
			fixture.body = changeRemoteStructuredName(t, fixture.body, tc.structured)
			fixture.body = bytes.Replace(fixture.body, []byte("FN:Alice Example\r\n"), []byte(tc.replacement), 1)
			fixture.etag = `"remote-edit"`
			_, err := service.Sync(t.Context(), SyncOptions{Full: true})
			require.NoError(err)

			person, err := st.GetPersonContext(t.Context(), personID)
			require.NoError(err)
			assert.Equal(new("Alice Example"), person.DisplayName, "a pull must not clear the local label")
			resource, err := carddavrepo.New(st.Core()).GetResourceForPerson(t.Context(), book.ID, personID)
			require.NoError(err)
			conflict, err := carddavrepo.New(st.Core()).GetUnresolvedConflictForMapping(t.Context(), book.ID, resource.Href)
			require.NoError(err)

			require.NoError(service.ResolveConflict(t.Context(), conflict.ID, ResolutionKeepRemote))
			person, err = st.GetPersonContext(t.Context(), personID)
			require.NoError(err)
			assert.Equal(tc.want, person.DisplayName)
			assert.NotContains(publicationFullNames(t, fixture.body), "Alice Example")
		})
	}
}

func TestPublicationKeepRemoteWithoutRenameKeepsLabelOwnership(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		label *string
	}{
		{name: "display-label", label: new("Alice Example")},
		{name: "nameless"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			assert := assert.New(t)
			require := require.New(t)
			fixture := &conflictMutationServer{}
			server := httptest.NewServer(fixture.handler(t))
			t.Cleanup(server.Close)
			service, st, personID, _ := seededMutationServiceForServer(t, server)
			person, err := st.GetPersonContext(t.Context(), personID)
			require.NoError(err)
			_, err = st.UpdatePersonDisplayNameContext(t.Context(), personID, person.Revision, tc.label)
			require.NoError(err)
			require.NoError(service.PublishPerson(t.Context(), personID))
			published := publicationFullNames(t, fixture.body)
			require.Len(published, 1)

			_, err = st.AddPersonContactPointContext(t.Context(), personID, store.PersonContactPointInput{
				AddressKind: store.ContactAddressEmail, OriginalValue: "local@example.test",
				Envelope: store.ValueEnvelopeInput{Source: store.ProvenanceUser},
			})
			require.NoError(err)
			fixture.body = bytes.Replace(fixture.body, []byte("END:VCARD"), []byte("NOTE:Remote edit\r\nEND:VCARD"), 1)
			fixture.etag, fixture.force412 = `"remote-edit"`, true
			var conflict *ConflictError
			require.ErrorAs(service.PublishPerson(t.Context(), personID), &conflict)
			require.NoError(service.ResolveConflict(t.Context(), conflict.ID, ResolutionKeepRemote))
			assert.Equal(published, publicationFullNames(t, fixture.body))
			names, err := st.ListPersonNamesContext(t.Context(), personID, true)
			require.NoError(err)
			assert.Empty(names, "an unrelated keep-remote must not import the label-owned FN")

			person, err = st.GetPersonContext(t.Context(), personID)
			require.NoError(err)
			_, err = st.UpdatePersonDisplayNameContext(t.Context(), personID, person.Revision, new("Renamed Example"))
			require.NoError(err)
			require.NoError(service.ReconcilePublications(t.Context()))
			assert.Equal([]string{"Renamed Example"}, publicationFullNames(t, fixture.body))
		})
	}
}

func TestPublicationRejectedRenameStaysRejectedAfterRemoteNameRemoval(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name               string
		unrenderableStruct bool
	}{
		{name: "no-other-name"},
		// A structured row with only its original value renders no FN, so the
		// label still replaces the removed name.
		{name: "unrenderable-structured-name", unrenderableStruct: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			assert := assert.New(t)
			require := require.New(t)
			fixture := &conflictMutationServer{}
			server := httptest.NewServer(fixture.handler(t))
			t.Cleanup(server.Close)
			service, st, personID, book := seededMutationServiceForServer(t, server)
			require.NoError(service.PublishPerson(t.Context(), personID))
			person, err := st.GetPersonContext(t.Context(), personID)
			require.NoError(err)
			_, err = st.UpdatePersonDisplayNameContext(t.Context(), personID, person.Revision, new("Local Example"))
			require.NoError(err)
			fixture.body = bytes.Replace(fixture.body, []byte("END:VCARD"), []byte("NOTE:Remote edit\r\nEND:VCARD"), 1)
			fixture.etag, fixture.force412 = `"remote-edit"`, true
			var conflict *ConflictError
			require.ErrorAs(service.PublishPerson(t.Context(), personID), &conflict)
			require.NoError(service.ResolveConflict(t.Context(), conflict.ID, ResolutionKeepRemote))
			require.Equal([]string{"Alice Example"}, publicationFullNames(t, fixture.body))
			if tc.unrenderableStruct {
				_, err = st.AddPersonNameContext(t.Context(), personID, store.PersonNameInput{
					NameKind: store.PersonNameStructured, OriginalValue: "Opaque Example",
					Envelope: store.ValueEnvelopeInput{Source: store.ProvenanceUser},
				})
				require.NoError(err)
				require.NoError(service.ReconcilePublications(t.Context()))
				require.Equal([]string{"Alice Example"}, publicationFullNames(t, fixture.body))
			}

			fixture.body = changeRemoteStructuredName(t, fixture.body, "N:;;;;")
			fixture.body = bytes.Replace(fixture.body, []byte("FN:Alice Example\r\n"), nil, 1)
			fixture.etag = `"remote-removal"`
			_, err = service.Sync(t.Context(), SyncOptions{Full: true})
			require.NoError(err)
			resource, err := carddavrepo.New(st.Core()).GetResourceForPerson(t.Context(), book.ID, personID)
			require.NoError(err)
			removal, err := carddavrepo.New(st.Core()).GetUnresolvedConflictForMapping(t.Context(), book.ID, resource.Href)
			require.NoError(err, "a pull must not let the rejected label replace the removed name")
			require.NoError(service.ResolveConflict(t.Context(), removal.ID, ResolutionKeepRemote))

			person, err = st.GetPersonContext(t.Context(), personID)
			require.NoError(err)
			assert.Nil(person.DisplayName)
			require.NoError(service.ReconcilePublications(t.Context()))
			assert.NotContains(publicationFullNames(t, fixture.body), "Local Example")
		})
	}
}

func TestPublicationLeavesStructuredNameEditedElsewhere(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	fixture := &conflictMutationServer{}
	server := httptest.NewServer(fixture.handler(t))
	t.Cleanup(server.Close)
	service, st, personID, _ := seededMutationServiceForServer(t, server)
	require.NoError(service.PublishPerson(t.Context(), personID))
	fixture.body = changeRemoteStructuredName(t, fixture.body, "N:;Zoe;;;")
	fixture.body = bytes.Replace(fixture.body, []byte("FN:Alice Example"), []byte("FN:Zoe"), 1)
	fixture.etag = `"remote-rename"`
	_, err := service.Sync(t.Context(), SyncOptions{Full: true})
	require.NoError(err)

	person, err := st.GetPersonContext(t.Context(), personID)
	require.NoError(err)
	renamed := "Zoe Example"
	_, err = st.UpdatePersonDisplayNameContext(t.Context(), personID, person.Revision, &renamed)
	require.NoError(err)
	_, err = st.AddPersonContactPointContext(t.Context(), personID, store.PersonContactPointInput{
		AddressKind: store.ContactAddressEmail, OriginalValue: "zoe@example.test",
		Envelope: store.ValueEnvelopeInput{Source: store.ProvenanceUser},
	})
	require.NoError(err)
	require.NoError(service.PublishPerson(t.Context(), personID))
	require.Contains(string(fixture.body), "zoe@example.test")
	require.Contains(string(fixture.body), "\r\nN:;Zoe;;;\r\n")
}

// Version 3.0 omits a pronunciation, so the N it sends instead is not the
// pronunciation's and can be renamed elsewhere.
func TestPublicationWithPronunciationAcceptsRemoteRename(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	fixture := &conflictMutationServer{}
	server := httptest.NewServer(fixture.handler(t))
	t.Cleanup(server.Close)
	service, st, personID, _ := seededMutationServiceForServer(t, server)
	_, err := st.AddPersonNameContext(t.Context(), personID, store.PersonNameInput{
		NameKind: store.PersonNamePhonetic, GivenName: new("Alis"), PhoneticSystem: new("ipa"),
		OriginalValue: ";Alis;;;", Envelope: store.ValueEnvelopeInput{Source: store.ProvenanceUser},
	})
	require.NoError(err)
	require.NoError(service.PublishPerson(t.Context(), personID))
	fixture.body = changeRemoteStructuredName(t, fixture.body, "N:;Zoe;;;")
	fixture.body = bytes.Replace(fixture.body, []byte("FN:Alice Example"), []byte("FN:Zoe"), 1)
	fixture.etag = `"remote-rename"`
	_, err = service.Sync(t.Context(), SyncOptions{Full: true})
	require.NoError(err)

	conflicts, err := carddavrepo.New(st.Core()).ListConflicts(t.Context(), true, carddavrecord.AllAccounts)
	require.NoError(err)
	require.Empty(conflicts)
	names, err := st.ListPersonNamesContext(t.Context(), personID, true)
	require.NoError(err)
	require.True(slices.ContainsFunc(names, func(name store.PersonName) bool {
		return name.NameKind == store.PersonNamePhonetic && name.GivenName != nil && *name.GivenName == "Alis"
	}))
}

func TestPublicationConvergedRenameKeepsLabelOwnership(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	require := require.New(t)
	fixture := &conflictMutationServer{}
	server := httptest.NewServer(fixture.handler(t))
	t.Cleanup(server.Close)
	service, st, personID, _ := seededMutationServiceForServer(t, server)
	require.NoError(service.PublishPerson(t.Context(), personID))
	person, err := st.GetPersonContext(t.Context(), personID)
	require.NoError(err)
	_, err = st.UpdatePersonDisplayNameContext(t.Context(), personID, person.Revision, new("Same Example"))
	require.NoError(err)
	fixture.body = changeRemoteStructuredName(t, fixture.body, "N:;Same Example;;;")
	fixture.body = bytes.Replace(fixture.body, []byte("FN:Alice Example"), []byte("FN:Same Example"), 1)
	fixture.etag = `"remote-same-rename"`
	_, err = service.Sync(t.Context(), SyncOptions{Full: true})
	require.NoError(err)
	conflicts, err := carddavrepo.New(st.Core()).ListConflicts(t.Context(), true, carddavrecord.AllAccounts)
	require.NoError(err)
	require.Empty(conflicts)

	person, err = st.GetPersonContext(t.Context(), personID)
	require.NoError(err)
	_, err = st.UpdatePersonDisplayNameContext(t.Context(), personID, person.Revision, new("Next Example"))
	require.NoError(err)
	require.NoError(service.ReconcilePublications(t.Context()))
	assert.Equal([]string{"Next Example"}, publicationFullNames(t, fixture.body))
}

func TestPublicationAcceptedRemoteNameKeepsParameters(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, fullName string
	}{
		{name: "language", fullName: "FN;LANGUAGE=fr:Remote Example"},
		{name: "type", fullName: "FN;TYPE=work:Remote Example"},
		// The published card is vCard 3.0, which spells preference as TYPE=pref.
		{name: "type-and-pref", fullName: "FN;TYPE=work,pref:Remote Example"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			assert := assert.New(t)
			require := require.New(t)
			fixture := &mutationFixture{reportCurrent: true}
			service, st, personID, _ := seededMutationService(t, fixture)
			require.NoError(service.PublishPerson(t.Context(), personID))
			fixture.body = bytes.Replace(fixture.body, []byte("FN:Alice Example"), []byte(tc.fullName), 1)
			fixture.etag = `"remote-edit"`
			_, err := service.Sync(t.Context(), SyncOptions{Full: true})
			require.NoError(err)
			names, err := st.ListPersonNamesContext(t.Context(), personID, true)
			require.NoError(err)
			require.Len(names, 1)
			assert.Equal(new("Remote Example"), names[0].Formatted)

			require.NoError(service.ReconcilePublications(t.Context()))
			assert.Equal(1, fixture.puts, string(fixture.body))
			assert.Contains(string(fixture.body), tc.fullName)
		})
	}
}

func TestPreviewPublicationReflectsChangedContactOwnership(t *testing.T) {
	service, st, owner, _ := seededMutationService(t, &mutationFixture{})
	participant, err := st.EnsureParticipant("shared@example.test", "Example", "example.test")
	require.NoError(t, err)
	person, _, err := st.CreatePersonFromParticipant(participant)
	require.NoError(t, err)
	before, err := service.PreviewPublication(t.Context(), person.ID)
	require.NoError(t, err)
	assert.Contains(t, before.VCard, "shared@example.test")
	_, err = st.AddPersonContactPointContext(t.Context(), owner, store.PersonContactPointInput{AddressKind: store.ContactAddressEmail, OriginalValue: "shared@example.test", Envelope: store.ValueEnvelopeInput{Source: store.ProvenanceUser}})
	require.NoError(t, err)
	after, err := service.PreviewPublication(t.Context(), person.ID)
	require.NoError(t, err)
	assert.NotContains(t, after.VCard, "shared@example.test")
	assert.NotEqual(t, before.ApprovalToken, after.ApprovalToken)
	require.ErrorIs(t, service.PublishReviewedPerson(t.Context(), person.ID, before.ApprovalToken), store.ErrCardDAVReviewStale)
}
