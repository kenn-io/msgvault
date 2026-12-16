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
	_, err = svc.Sync(ctx, SyncOptions{Trigger: store.CardDAVSyncTriggerScheduled})
	require.NoError(t, err)
	require.Contains(t, remote.cards, book.CanonicalURL+alice.VCardUID)

	blocked := policyPerson(t, svc.store, "Needs review")
	appendInferenceReviewNote(t, svc.store, blocked.ID, "Inferred detail")
	bob := policyPerson(t, svc.store, "Bob")
	result, err := svc.Sync(ctx, SyncOptions{})
	require.NoError(t, err)
	assert.Equal(t, 1, result.AutoPublished)
	assert.Equal(t, 1, result.PublicationHeld)
	assert.Equal(t, 2, remote.puts)
	assert.Contains(t, remote.cards, book.CanonicalURL+bob.VCardUID)
	assert.NotContains(t, remote.cards, book.CanonicalURL+blocked.VCardUID)

	setPublishPolicy(t, svc, book.ID, "manual")
	policyPerson(t, svc.store, "Carol")
	addProjectedEmail(t, svc.store, bob.ID)
	_, err = svc.Sync(ctx, SyncOptions{})
	require.NoError(t, err)
	assert.Len(t, remote.cards, 2)
	assert.Equal(t, 3, remote.puts, "existing publications still update under manual")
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
	var count int
	require.NoError(t, svc.store.DB().QueryRowContext(ctx, `SELECT COUNT(*) FROM carddav_publication_optouts`).Scan(&count))
	assert.Zero(t, count)

	// A deletion without competing local edits never asks for acceptance.
	href := book.CanonicalURL + person.VCardUID
	require.NoError(t, remote.Delete(ctx, href, remote.etags[href]))
	_, err := svc.Sync(ctx, SyncOptions{})
	require.NoError(t, err)
	assert.Contains(t, remote.cards, href)
}

func TestPublishPolicyAcceptRemoteDeletion(t *testing.T) {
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
			_, err = svc.Sync(ctx, SyncOptions{})
			require.NoError(t, err)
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
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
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
			time.Sleep(9 * time.Second)
			release()
			err = <-done
			if i == 0 {
				require.ErrorIs(t, err, errPublicationIncomplete)
				finish := cardDAVSyncRunFinish(SyncResult{Books: 1}, err)
				assert.Equal(t, store.CardDAVSyncRunPartial, finish.State)
				assert.Equal(t, "safety_limit", finish.ErrorCode)
				assert.Contains(t, finish.ErrorMessage, "publication")
				assert.Zero(t, remote.puts)
			} else {
				require.NoError(t, err)
				assert.Contains(t, remote.cards, book.CanonicalURL+eligible.VCardUID)
				assert.Equal(t, 1, result.AutoPublished)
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
			_, plan, err := svc.currentPublicationPlan(t.Context(), person.ID)
			require.NoError(t, err)
			plan.AutoPublish = true
			ids, _, err := svc.store.ListCardDAVAutoPublishPersonIDsContext(t.Context(), book.AccountID)
			require.NoError(t, err)
			require.Equal(t, []int64{person.ID}, ids)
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

			// A change after rendering must also win inside the prepare transaction.
			prepared, err := svc.store.PrepareCardDAVPublicationContext(t.Context(), plan)
			if change == "transfer" {
				require.ErrorIs(t, err, store.ErrCardDAVNoWriteTarget)
			} else {
				require.NoError(t, err)
				assert.True(t, prepared.Noop)
			}
			if change == "unpublish" || change == "before first publish" {
				ids, _, err := svc.store.ListCardDAVAutoPublishPersonIDsContext(t.Context(), book.AccountID)
				require.NoError(t, err)
				assert.NotContains(t, ids, person.ID)
			}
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
	_, err = svc.store.DB().ExecContext(ctx, svc.store.Rebind(`UPDATE carddav_resources SET remote_body = ? WHERE href = ?`), group, groupHref)
	require.NoError(t, err)
	setPublishPolicy(t, svc, book.ID, "all")
	require.NoError(t, svc.publishByPolicy(ctx, book, &SyncResult{}))
	assert.Zero(t, remote.puts)
	ids, err := svc.store.ListCardDAVPublicationPersonIDsContext(ctx, book.AccountID)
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
	_, plan, err := svc.currentPublicationPlan(ctx, first.ID)
	require.NoError(t, err)
	plan.AutoPublish = true
	remote.set(book.CanonicalURL+"shared", conflictCardWithEmail("shared", "Shared", "alice.updated@example.test"))
	result, err := svc.Sync(ctx, SyncOptions{})
	require.NoError(t, err)
	assert.Equal(t, 2, result.PublicationHeld)
	assert.Zero(t, remote.puts)
	prepared, err := svc.store.PrepareCardDAVPublicationContext(ctx, plan)
	require.NoError(t, err)
	assert.True(t, prepared.Noop, "an ambiguity discovered after rendering must still block the write")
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
	_, plan, err := svc.currentPublicationPlan(ctx, id)
	require.NoError(t, err)
	plan.AutoPublish = true

	require.NoError(t, other.Delete(ctx, href, other.etags[href]))
	_, err = source.Sync(ctx, SyncOptions{})
	require.NoError(t, err)
	conflicts, err := source.ListConflicts(ctx)
	require.NoError(t, err)
	require.Len(t, conflicts, 1)
	prepared, err := svc.store.PrepareCardDAVPublicationContext(ctx, plan)
	require.NoError(t, err)
	assert.True(t, prepared.Noop)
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
	_, plan, err := svc.currentPublicationPlan(ctx, id)
	require.NoError(t, err)
	other.set(href, conflictCard("alice", "Contested"))
	_, err = source.Sync(ctx, SyncOptions{})
	require.NoError(t, err)
	conflicts, err := source.ListConflicts(ctx)
	require.NoError(t, err)
	require.Len(t, conflicts, 1)
	// The other book changed after rendering, without changing the target fence.
	_, err = svc.store.PrepareCardDAVPublicationContext(ctx, plan)
	require.ErrorIs(t, err, store.ErrCardDAVPublicationHeld)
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
	for _, uid := range []string{"10000000-0000-4000-8000-000000000001", "alice"} {
		t.Run(uid, func(t *testing.T) {
			ctx := t.Context()
			svc, remote, book := newPolicyService(t)
			source, other, work := policySource(t, svc)
			href := work.CanonicalURL + "alice"
			other.set(href, conflictCard(uid, "Alice"))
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
			require.NoError(t, source.SetBookRoles(ctx, work.ID, BookRoles{Subscribed: true, LookupSource: true}))
			_, err = source.Sync(ctx, SyncOptions{})
			require.NoError(t, err)
			setPublishPolicy(t, svc, book.ID, "all")
			_, err = svc.Sync(ctx, SyncOptions{})
			require.NoError(t, err)
			assert.Empty(t, remote.cards)
			reimport, err := svc.store.GetCardDAVResourceContext(ctx, work.ID, href)
			require.NoError(t, err)
			require.NotNil(t, reimport.PersonID)
			if uid == "alice" {
				assert.NotEqual(t, id, *reimport.PersonID, "exclusions must not establish an identity match")
			}
			require.NoError(t, svc.PublishPerson(ctx, *reimport.PersonID))
			assert.Equal(t, 1, remote.puts)
		})
	}
}

func TestPublishPolicyCleansUpDisputedBindings(t *testing.T) {
	ctx := t.Context()
	svc, remote, book := newPolicyService(t)
	email := "alice.updated@example.test"
	participant, err := svc.store.EnsureParticipantContext(ctx, email, "Alice", "example.test")
	require.NoError(t, err)
	remote.set(book.CanonicalURL+"alice", conflictCardWithEmail("alice", "Alice", email))
	_, err = svc.Sync(ctx, SyncOptions{})
	require.NoError(t, err)
	owner, err := svc.store.PersonForParticipantsContext(ctx, []int64{participant})
	require.NoError(t, err)
	require.NotNil(t, owner)
	require.NoError(t, svc.UnpublishPerson(ctx, owner.ID))
	other := policyPerson(t, svc.store, "Other")
	addProjectedEmail(t, svc.store, other.ID)
	setPublishPolicy(t, svc, book.ID, "all")
	// Check at the individual commit boundary, before a sweep can finish.
	require.NoError(t, svc.mutate(ctx, Mutation{PersonID: other.ID, Desired: true, autoPublishBookID: book.ID}))
	require.Equal(t, 1, remote.puts)
	owner, err = svc.store.PersonForParticipantsContext(ctx, []int64{participant})
	require.NoError(t, err)
	assert.Nil(t, owner, "a competing card must release the automatic binding")
}
