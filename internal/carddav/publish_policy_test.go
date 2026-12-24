package carddav

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/store"
)

func newPolicyService(t *testing.T) (*Service, *memoryRemote, store.CardDAVAddressBook) {
	t.Helper()
	st, book := memoryBook(t)
	remote := newMemoryRemote()
	return NewRemoteService(st, remote), remote, book
}

func setPublishPolicy(t *testing.T, svc *Service, bookID int64, policy string) {
	t.Helper()
	require.NoError(t, svc.SetBookRoles(t.Context(), bookID, BookRoles{
		WriteTarget: true, Subscribed: true, LookupSource: true, PublishPolicy: &policy,
	}))
}

func policyPerson(t *testing.T, st *store.Store, name string) *store.Person {
	t.Helper()
	person, err := st.CreateStandalonePersonContext(t.Context(), store.PersonCreateInput{Name: name, Source: store.ProvenanceUser})
	require.NoError(t, err)
	return person
}

func TestPublishPolicySyncNewPeople(t *testing.T) {
	ctx := t.Context()
	svc, remote, book := newPolicyService(t)
	participant, err := svc.store.EnsureParticipantContext(ctx, "alice@example.com", "Alice", "example.com")
	require.NoError(t, err)
	alice, _, err := svc.store.CreatePersonFromParticipantContext(ctx, participant)
	require.NoError(t, err)
	_, err = svc.Sync(ctx, SyncOptions{})
	require.NoError(t, err)
	assert.Zero(t, remote.puts)

	setPublishPolicy(t, svc, book.ID, "all")
	_, err = svc.Sync(ctx, SyncOptions{})
	require.NoError(t, err)
	require.Contains(t, remote.cards, book.CanonicalURL+alice.VCardUID)

	blocked := policyPerson(t, svc.store, "Needs review")
	appendInferenceReviewNote(t, svc.store, blocked.ID, "Inferred detail")
	bob := policyPerson(t, svc.store, "Bob")
	result, err := svc.Sync(ctx, SyncOptions{})
	require.NoError(t, err)
	assert.Equal(t, 1, result.PublicationHeld)
	assert.Equal(t, 2, remote.puts)
	assert.Contains(t, remote.cards, book.CanonicalURL+bob.VCardUID)
	assert.NotContains(t, remote.cards, book.CanonicalURL+blocked.VCardUID)

	setPublishPolicy(t, svc, book.ID, "manual")
	carol := policyPerson(t, svc.store, "Carol")
	_, err = svc.Sync(ctx, SyncOptions{})
	require.NoError(t, err)
	assert.Len(t, remote.cards, 2)
	assert.NotContains(t, remote.cards, book.CanonicalURL+carol.VCardUID)
}

func TestPublishPolicyUnpublishSurvivesSync(t *testing.T) {
	ctx := t.Context()
	svc, remote, book := newPolicyService(t)
	person := policyPerson(t, svc.store, "Alice")
	require.NoError(t, svc.PublishPerson(ctx, person.ID))
	require.NoError(t, svc.UnpublishPerson(ctx, person.ID))
	setPublishPolicy(t, svc, book.ID, "all")
	for range 2 {
		_, err := svc.Sync(ctx, SyncOptions{})
		require.NoError(t, err)
		assert.Empty(t, remote.cards)
	}
	require.NoError(t, svc.PublishPerson(ctx, person.ID))
	assert.Equal(t, 2, remote.puts)
	assert.Contains(t, remote.cards, book.CanonicalURL+person.VCardUID)
}

func TestUnpublishUnpublishedRequiresApprovedTarget(t *testing.T) {
	svc, _, book := newPolicyService(t)
	person := policyPerson(t, svc.store, "Synthetic Person")
	setPublishPolicy(t, svc, book.ID, "all")
	require.ErrorIs(t, svc.UnpublishPersonFromBook(t.Context(), person.ID, book.ID+1), store.ErrCardDAVPublicationChanged)
	require.ErrorIs(t, svc.UnpublishPersonFromBook(t.Context(), person.ID, book.ID), store.ErrCardDAVPublicationChanged)
	ids, _, err := svc.store.ListCardDAVAutoPublishPersonIDsContext(t.Context(), book.AccountID)
	require.NoError(t, err)
	assert.Contains(t, ids, person.ID)
	require.NoError(t, svc.store.SetCardDAVBookRolesContext(t.Context(), book.ID, store.CardDAVBookRoles{IsSubscribed: true}, nil))
	require.ErrorIs(t, svc.UnpublishPersonFromBook(t.Context(), person.ID, book.ID), store.ErrCardDAVPublicationChanged)
	require.NoError(t, svc.UnpublishPerson(t.Context(), person.ID))
	require.ErrorIs(t, svc.UnpublishPerson(t.Context(), person.ID+100000), store.ErrPersonNotFound)
}

func TestPublishPolicyAcceptRemoteDeletion(t *testing.T) {
	for _, policy := range []string{"manual", "all"} {
		t.Run("published without local edits from "+policy, func(t *testing.T) {
			ctx := t.Context()
			svc, remote, book := newPolicyService(t)
			setPublishPolicy(t, svc, book.ID, policy)
			person := policyPerson(t, svc.store, "Alice")
			require.NoError(t, svc.PublishPerson(ctx, person.ID))
			href := book.CanonicalURL + person.VCardUID
			require.Contains(t, remote.cards, href)
			if policy == "manual" {
				_, err := svc.Sync(ctx, SyncOptions{})
				require.NoError(t, err)
			}
			require.NoError(t, remote.Delete(ctx, href, remote.etags[href]))
			setPublishPolicy(t, svc, book.ID, "all")
			for range 2 {
				_, err := svc.Sync(ctx, SyncOptions{})
				require.NoError(t, err)
				assert.Empty(t, remote.cards)
			}
		})
	}

	for _, tc := range []struct {
		name      string
		published bool
	}{{"imported", false}, {"published", true}} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			svc, remote, book := newPolicyService(t)
			href := book.CanonicalURL + "alice"
			remote.set(href, conflictCard("alice", "Alice"))
			if tc.published {
				setPublishPolicy(t, svc, book.ID, "all")
			}
			_, err := svc.Sync(ctx, SyncOptions{})
			require.NoError(t, err)
			resource, err := svc.store.GetCardDAVResourceContext(ctx, book.ID, href)
			require.NoError(t, err)
			require.NotNil(t, resource.PersonID)
			id := *resource.PersonID
			assert.Zero(t, remote.puts, "adoption should not rewrite an unchanged card")
			view, err := svc.PublicationView(ctx, id)
			require.NoError(t, err)
			require.Equal(t, tc.published, view.Desired)

			addProjectedEmail(t, svc.store, id)
			require.NoError(t, remote.Delete(ctx, href, remote.etags[href]))
			setPublishPolicy(t, svc, book.ID, "all")
			_, err = svc.Sync(ctx, SyncOptions{})
			require.NoError(t, err)
			conflicts, err := svc.ListConflicts(ctx)
			require.NoError(t, err)
			require.Len(t, conflicts, 1)
			require.True(t, conflicts[0].RemoteTombstone)
			assert.Empty(t, remote.cards)
			require.NoError(t, svc.ResolveConflict(ctx, conflicts[0].ID, ResolutionKeepRemote))
			for range 2 {
				_, err = svc.Sync(ctx, SyncOptions{})
				require.NoError(t, err)
				assert.Empty(t, remote.cards)
			}
			_, err = svc.store.GetPersonContext(ctx, id)
			require.NoError(t, err)
			assert.Empty(t, remote.cards)
		})
	}
}

func TestPublishPolicyStopsOnPullFailureAndRetryGate(t *testing.T) {
	svc, remote, book := newPolicyService(t)
	setPublishPolicy(t, svc, book.ID, "all")
	policyPerson(t, svc.store, "Alice")
	policyPerson(t, svc.store, "Bob")
	remote.pullErr = errors.New("incomplete target pull")
	_, err := svc.Sync(t.Context(), SyncOptions{})
	require.ErrorIs(t, err, remote.pullErr)
	assert.Zero(t, remote.puts)
	remote.pullErr = nil
	remote.writeErr = &StatusError{StatusCode: http.StatusTooManyRequests, RetryAfter: time.Minute}
	_, err = svc.Sync(t.Context(), SyncOptions{})
	require.ErrorIs(t, err, remote.writeErr)
	assert.Equal(t, 1, remote.failed)
}

func TestPublishPolicyProgressUnderRepeatedShortDeadlines(t *testing.T) {
	svc, remote, book := newPolicyService(t)
	setPublishPolicy(t, svc, book.ID, "all")
	blocked := policyPerson(t, svc.store, "Review")
	appendInferenceReviewNote(t, svc.store, blocked.ID, "Needs approval")
	eligible := policyPerson(t, svc.store, "Alice")
	synctest.Test(t, func(t *testing.T) {
		for i := range 2 {
			deadline := time.Now().Add(10 * time.Second)
			ctx, cancel := context.WithDeadline(t.Context(), deadline)
			defer cancel()
			// The blocked candidate uses the available time in both runs.
			book.SyncRevision = int64(i)
			release, err := svc.store.AcquireCardDAVPersonOperation(ctx, blocked.ID)
			require.NoError(t, err)
			defer release()
			done := make(chan error, 1)
			var result SyncResult
			go func() { done <- svc.publishByPolicy(ctx, book, &result) }()
			synctest.Wait()
			synctest.Sleep(time.Until(deadline) - time.Nanosecond)
			release()
			err = <-done
			if i == 0 {
				require.ErrorIs(t, err, errPublicationIncomplete)
				assert.Zero(t, remote.puts)
			} else {
				require.NoError(t, err)
				assert.Contains(t, remote.cards, book.CanonicalURL+eligible.VCardUID)
			}
			assert.Equal(t, 1, result.PublicationHeld)
		}
	})
}

func TestPublishPolicyStaleCandidate(t *testing.T) {
	for _, change := range []string{"unpublish", "before first publish", "manual", "transfer", "new publication"} {
		t.Run(change, func(t *testing.T) {
			svc, remote, book := newPolicyService(t)
			setPublishPolicy(t, svc, book.ID, "all")
			person := policyPerson(t, svc.store, "Alice")
			synctest.Test(t, func(t *testing.T) {
				ctx := t.Context()
				release, err := svc.store.AcquireCardDAVPersonOperation(ctx, person.ID)
				require.NoError(t, err)
				defer release()
				done := make(chan error, 1)
				go func() {
					done <- svc.mutate(ctx, Mutation{PersonID: person.ID, Desired: true, autoPublishBookID: book.ID})
				}()
				synctest.Wait()
				select {
				case err := <-done:
					require.FailNow(t, "automatic publish bypassed the person lock", "%v", err)
				default:
				}
				switch change {
				case "unpublish", "new publication":
					require.NoError(t, svc.mutateUnlocked(ctx, Mutation{PersonID: person.ID, Desired: true}))
					if change == "unpublish" {
						require.NoError(t, svc.mutateUnlocked(ctx, Mutation{PersonID: person.ID}))
					} else {
						addProjectedEmail(t, svc.store, person.ID)
					}
				case "before first publish":
					require.NoError(t, svc.mutateUnlocked(ctx, Mutation{PersonID: person.ID}))
				case "manual":
					setPublishPolicy(t, svc, book.ID, "manual")
				case "transfer":
					_, books, err := svc.store.ReplaceCardDAVDiscoveryContext(ctx, store.CardDAVDiscoveryInput{
						BaseURL: "https://memory.test", Username: "alice", PrincipalURL: "https://memory.test/principal/", HomeURL: "https://memory.test/books/",
						Books: []store.CardDAVDiscoveredBook{{CanonicalURL: book.CanonicalURL}, {CanonicalURL: "https://memory.test/books/other/", DiscoveryIndex: 1}},
					})
					require.NoError(t, err)
					setPublishPolicy(t, svc, books[1].ID, "all")
				}
				puts := remote.puts
				release()
				require.ErrorIs(t, <-done, store.ErrCardDAVPublicationChanged)
				assert.Equal(t, puts, remote.puts)
			})
		})
	}
}

func TestPublishPolicySkipsAmbiguousAndGroupCards(t *testing.T) {
	ctx := t.Context()
	svc, remote, book := newPolicyService(t)
	groupHref := book.CanonicalURL + "group"
	first := book.CanonicalURL + "first"
	duplicate := conflictCard("10000000-0000-4000-8000-000000000001", "Duplicate")
	remote.set(first, duplicate)
	remote.set(groupHref, conflictCard("group", "Family"))
	_, err := svc.Sync(ctx, SyncOptions{})
	require.NoError(t, err)
	remote.set(book.CanonicalURL+"second", duplicate)
	_, err = svc.Sync(ctx, SyncOptions{})
	require.NoError(t, err)
	resource, err := svc.store.GetCardDAVResourceContext(ctx, book.ID, first)
	require.NoError(t, err)
	require.NotNil(t, resource.PersonID)
	_, err = svc.store.GetCardDAVResourceForPersonContext(ctx, book.ID, *resource.PersonID)
	require.ErrorIs(t, err, store.ErrCardDAVResourceAmbiguous)
	// A legacy mapping can still hold a group, even though new pulls filter them.
	group := []byte("BEGIN:VCARD\r\nVERSION:4.0\r\nUID:group\r\nFN:Family\r\nKIND:group\r\nEND:VCARD\r\n")
	update, err := svc.store.DB().ExecContext(ctx, svc.store.Rebind(`UPDATE carddav_resources SET remote_body = ? WHERE href = ?`), group, groupHref)
	require.NoError(t, err)
	affected, err := update.RowsAffected()
	require.NoError(t, err)
	require.Equal(t, int64(1), affected)
	setPublishPolicy(t, svc, book.ID, "all")
	var result SyncResult
	require.NoError(t, svc.publishByPolicy(ctx, book, &result))
	assert.Equal(t, 2, result.PublicationHeld)
	assert.Zero(t, remote.puts)
	ids, err := svc.store.ListCardDAVPublicationPersonIDsContext(ctx, book.AccountID, false)
	require.NoError(t, err)
	assert.Empty(t, ids)
}

func policySource(t *testing.T, svc *Service) (*Service, *memoryRemote, store.CardDAVAddressBook) {
	t.Helper()
	ctx := t.Context()
	account, books, err := svc.store.ReplaceCardDAVDiscoveryContext(ctx, store.CardDAVDiscoveryInput{
		ConnectionName: "work", BaseURL: "https://work.test", Username: "alice",
		PrincipalURL: "https://work.test/principal/", HomeURL: "https://work.test/books/",
		Books: []store.CardDAVDiscoveredBook{{CanonicalURL: "https://work.test/books/contacts/", CanCreate: new(true)}},
	})
	require.NoError(t, err)
	other := newMemoryRemote()
	source := NewRemoteService(svc.store, other).ForConnection("work", account.ConnectionGeneration)
	require.NoError(t, source.SetBookRoles(ctx, books[0].ID, BookRoles{Subscribed: true, LookupSource: true}))
	return source, other, books[0]
}

func TestPublishPolicyOnlyRunsForTargetConnection(t *testing.T) {
	ctx := t.Context()
	svc, remote, book := newPolicyService(t)
	setPublishPolicy(t, svc, book.ID, "all")
	policyPerson(t, svc.store, "Alice")
	source, other, _ := policySource(t, svc)
	_, err := source.Sync(ctx, SyncOptions{})
	require.NoError(t, err)
	assert.Zero(t, other.puts)
	assert.Zero(t, remote.puts)
}

func TestPublishPolicyHoldsAmbiguousIdentity(t *testing.T) {
	ctx := t.Context()
	svc, remote, book := newPolicyService(t)
	setPublishPolicy(t, svc, book.ID, "all")
	first := policyPerson(t, svc.store, "First")
	second := policyPerson(t, svc.store, "Second")
	addProjectedEmail(t, svc.store, first.ID)
	addProjectedEmail(t, svc.store, second.ID)
	remote.set(book.CanonicalURL+"shared", conflictCardWithEmail("shared", "Shared", "alice.updated@example.test"))
	result, err := svc.Sync(ctx, SyncOptions{})
	require.NoError(t, err)
	assert.Equal(t, 2, result.PublicationHeld)
	assert.Zero(t, remote.puts)
}

func TestPublishPolicyRejectedCardDoesNotBlockImport(t *testing.T) {
	ctx := t.Context()
	svc, remote, book := newPolicyService(t)
	setPublishPolicy(t, svc, book.ID, "all")
	policyPerson(t, svc.store, "Alice")
	remote.writeErr = &StatusError{StatusCode: http.StatusBadRequest}
	_, err := svc.Sync(ctx, SyncOptions{})
	require.ErrorIs(t, err, remote.writeErr)
	require.ErrorContains(t, err, "Alice")
	runs, err := svc.store.ListCardDAVSyncRunsContext(ctx, 1, nil, store.AllCardDAVAccounts)
	require.NoError(t, err)
	require.Len(t, runs, 1)
	assert.Equal(t, "upstream_failed", runs[0].ErrorCode)
	assert.NotContains(t, runs[0].ErrorMessage, "Alice")

	remote.set(book.CanonicalURL+"bob", conflictCard("bob", "Bob"))
	result, err := svc.Sync(ctx, SyncOptions{})
	require.ErrorIs(t, err, remote.writeErr)
	code, message := SyncFailure(err)
	assert.Equal(t, "publication_failed", code)
	assert.Contains(t, message, "Alice")
	assert.Equal(t, 1, result.Created)
}

func TestSyncFailureNamesTheRejectedPerson(t *testing.T) {
	svc, _, _ := newPolicyService(t)
	local := policyPerson(t, svc.store, "Local Failure")
	rejected := policyPerson(t, svc.store, "Rejected Card")
	code, message := SyncFailure(errors.Join(
		svc.publicationFailure(t.Context(), local.ID, errors.New("database is locked")),
		svc.publicationFailure(t.Context(), rejected.ID, &StatusError{StatusCode: http.StatusBadRequest}),
	))
	assert.Equal(t, "publication_failed", code)
	assert.Contains(t, message, "Rejected Card")
	assert.NotContains(t, message, "Local Failure")
}

func TestPublishPolicyRetryHoldsConflictInAnotherBook(t *testing.T) {
	for _, policy := range []string{"manual", "all"} {
		t.Run(policy, func(t *testing.T) {
			ctx := t.Context()
			svc, remote, book := newPolicyService(t)
			setPublishPolicy(t, svc, book.ID, policy)
			source, other, work := policySource(t, svc)
			href := work.CanonicalURL + "alice"
			other.set(href, conflictCard("alice", "Alice"))
			_, err := source.Sync(ctx, SyncOptions{})
			require.NoError(t, err)
			resource, err := svc.store.GetCardDAVResourceContext(ctx, work.ID, href)
			require.NoError(t, err)
			require.NotNil(t, resource.PersonID)
			addProjectedEmail(t, svc.store, *resource.PersonID)
			remote.writeErr = &StatusError{StatusCode: http.StatusInternalServerError}
			err = svc.PublishPerson(ctx, *resource.PersonID)
			require.ErrorIs(t, err, remote.writeErr)
			remote.writeErr = nil
			require.NoError(t, other.Delete(ctx, href, other.etags[href]))
			_, err = source.Sync(ctx, SyncOptions{})
			require.NoError(t, err)
			conflicts, err := source.ListConflicts(ctx)
			require.NoError(t, err)
			require.Len(t, conflicts, 1)
			result, err := svc.Sync(ctx, SyncOptions{})
			if policy == "all" {
				assert.Equal(t, 1, result.PublicationHeld)
			}
			require.NoError(t, err)
			assert.Empty(t, remote.cards)
		})
	}
}

func TestPublishPolicyHoldsConflictInAnotherBook(t *testing.T) {
	ctx := t.Context()
	svc, remote, book := newPolicyService(t)
	setPublishPolicy(t, svc, book.ID, "all")
	source, other, work := policySource(t, svc)
	href := work.CanonicalURL + "alice"
	other.set(href, conflictCard("alice", "Alice"))
	_, err := source.Sync(ctx, SyncOptions{})
	require.NoError(t, err)
	resource, err := svc.store.GetCardDAVResourceContext(ctx, work.ID, href)
	require.NoError(t, err)
	require.NotNil(t, resource.PersonID)
	id := *resource.PersonID
	addProjectedEmail(t, svc.store, id)
	require.NoError(t, other.Delete(ctx, href, other.etags[href]))
	_, err = source.Sync(ctx, SyncOptions{})
	require.NoError(t, err)
	conflicts, err := source.ListConflicts(ctx)
	require.NoError(t, err)
	require.Len(t, conflicts, 1)
	result, err := svc.Sync(ctx, SyncOptions{})
	require.NoError(t, err)
	assert.Equal(t, 1, result.PublicationHeld)
	assert.Empty(t, remote.cards)

	require.NoError(t, source.ResolveConflict(ctx, conflicts[0].ID, ResolutionKeepRemote))
	_, err = svc.Sync(ctx, SyncOptions{})
	require.NoError(t, err)
	assert.Equal(t, 1, remote.puts, "accepting deletion opts out only in the source book")
}

func TestPublishPolicyReconcilesSourceChangesUntilConflict(t *testing.T) {
	ctx := t.Context()
	svc, remote, book := newPolicyService(t)
	setPublishPolicy(t, svc, book.ID, "all")
	source, other, work := policySource(t, svc)
	href := work.CanonicalURL + "alice"
	for _, name := range []string{"Alice", "Alice Updated", "Alice Again"} {
		other.set(href, conflictCard("alice", name))
		_, err := source.Sync(ctx, SyncOptions{})
		require.NoError(t, err)
		_, err = svc.Sync(ctx, SyncOptions{})
		require.NoError(t, err)
		require.Len(t, remote.cards, 1)
		for _, body := range remote.cards {
			assert.Contains(t, string(body), "FN:"+name+"\r\n")
		}
	}
	resource, err := svc.store.GetCardDAVResourceContext(ctx, work.ID, href)
	require.NoError(t, err)
	require.NotNil(t, resource.PersonID)
	id := *resource.PersonID
	addProjectedEmail(t, svc.store, id)
	other.set(href, conflictCard("alice", "Contested"))
	_, err = source.Sync(ctx, SyncOptions{})
	require.NoError(t, err)
	conflicts, err := source.ListConflicts(ctx)
	require.NoError(t, err)
	require.Len(t, conflicts, 1)
	puts := remote.puts
	result, err := svc.Sync(ctx, SyncOptions{})
	require.NoError(t, err)
	assert.Equal(t, 1, result.PublicationHeld)
	assert.Equal(t, puts, remote.puts)
	require.NoError(t, source.ResolveConflict(ctx, conflicts[0].ID, ResolutionKeepRemote))
	_, err = svc.Sync(ctx, SyncOptions{})
	require.NoError(t, err)
	assert.Equal(t, puts+1, remote.puts)
}

func TestPublishPolicyOptOutAllowsSourceChanges(t *testing.T) {
	ctx := t.Context()
	svc, remote, book := newPolicyService(t)
	source, other, work := policySource(t, svc)
	href := work.CanonicalURL + "alice"
	other.set(href, conflictCard("alice", "Alice"))
	_, err := source.Sync(ctx, SyncOptions{})
	require.NoError(t, err)
	resource, err := svc.store.GetCardDAVResourceContext(ctx, work.ID, href)
	require.NoError(t, err)
	require.NotNil(t, resource.PersonID)
	require.NoError(t, svc.UnpublishPerson(ctx, *resource.PersonID))
	other.set(href, conflictCard("alice", "Alice Updated"))
	other.set(work.CanonicalURL+"another", conflictCard("another", "Alice"))
	_, err = source.Sync(ctx, SyncOptions{})
	require.NoError(t, err)
	person, err := svc.store.GetPersonContext(ctx, *resource.PersonID)
	require.NoError(t, err)
	require.NotNil(t, person.DisplayName)
	assert.Equal(t, "Alice Updated", *person.DisplayName)
	setPublishPolicy(t, svc, book.ID, "all")
	_, err = svc.Sync(ctx, SyncOptions{})
	require.NoError(t, err)
	assert.Len(t, remote.cards, 1, "a matching name in a different resource is not an opt-out")
	assert.NotContains(t, remote.cards, book.CanonicalURL+person.VCardUID)
}

func TestPublishPolicyOptOutSurvivesSourceUnsubscribe(t *testing.T) {
	for _, uid := range []string{"10000000-0000-4000-8000-000000000001", "replacement"} {
		t.Run(uid, func(t *testing.T) {
			ctx := t.Context()
			svc, remote, book := newPolicyService(t)
			source, other, work := policySource(t, svc)
			href := work.CanonicalURL + "alice"
			other.set(href, conflictCard("10000000-0000-4000-8000-000000000001", "Alice"))
			_, err := source.Sync(ctx, SyncOptions{})
			require.NoError(t, err)
			resource, err := svc.store.GetCardDAVResourceContext(ctx, work.ID, href)
			require.NoError(t, err)
			require.NotNil(t, resource.PersonID)
			id := *resource.PersonID
			require.NoError(t, svc.UnpublishPerson(ctx, id))
			require.NoError(t, source.SetBookRoles(ctx, work.ID, BookRoles{}))
			_, err = svc.store.GetPersonContext(ctx, id)
			require.NoError(t, err)
			other.set(href, conflictCard(uid, "Alice"))
			require.NoError(t, source.SetBookRoles(ctx, work.ID, BookRoles{Subscribed: true, LookupSource: true}))
			_, err = source.Sync(ctx, SyncOptions{})
			require.NoError(t, err)
			setPublishPolicy(t, svc, book.ID, "all")
			_, err = svc.Sync(ctx, SyncOptions{})
			require.NoError(t, err)
			reimport, err := svc.store.GetCardDAVResourceContext(ctx, work.ID, href)
			require.NoError(t, err)
			require.NotNil(t, reimport.PersonID)
			if uid == "replacement" {
				assert.Len(t, remote.cards, 1)
				assert.NotEqual(t, id, *reimport.PersonID, "exclusions must not establish an identity match")
				return
			}
			assert.Empty(t, remote.cards)
			require.NoError(t, svc.PublishPerson(ctx, *reimport.PersonID))
			assert.Equal(t, 1, remote.puts)
		})
	}
}
