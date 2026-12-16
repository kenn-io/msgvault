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
	"go.kenn.io/msgvault/internal/testutil"
)

type policyRemote struct {
	*memoryRemote
	pullErr error
}

func (r *policyRemote) Limits() (time.Duration, int64) {
	return 5 * time.Minute, defaultOperationBytes
}

func (r *policyRemote) Pull(ctx context.Context, book store.CardDAVAddressBook, token string, budget *Budget) (store.CardDAVSyncPlan, error) {
	if r.pullErr != nil {
		return store.CardDAVSyncPlan{}, r.pullErr
	}
	return r.memoryRemote.Pull(ctx, book, token, budget)
}

func newPolicyService(t *testing.T) (*Service, *policyRemote, store.CardDAVAddressBook) {
	t.Helper()
	st := testutil.NewTestStore(t)
	_, books, err := st.ReplaceCardDAVDiscoveryContext(t.Context(), store.CardDAVDiscoveryInput{
		BaseURL: "https://memory.test", Username: "alice", PrincipalURL: "https://memory.test/principal/", HomeURL: "https://memory.test/books/",
		Books: []store.CardDAVDiscoveredBook{{CanonicalURL: "https://memory.test/books/personal/", DisplayName: "Personal", CanCreate: new(true)}},
	})
	require.NoError(t, err)
	remote := &policyRemote{memoryRemote: newMemoryRemote()}
	return NewRemoteService(st, remote), remote, books[0]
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
	_, err = svc.Sync(ctx, SyncOptions{})
	require.NoError(t, err)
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

func TestPublishPolicyStopsBeforeDeadline(t *testing.T) {
	svc, remote, book := newPolicyService(t)
	setPublishPolicy(t, svc, book.ID, "all")
	person := policyPerson(t, svc.store, "Review")
	appendInferenceReviewNote(t, svc.store, person.ID, "Needs approval")
	policyPerson(t, svc.store, "Alice")
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), time.Minute+time.Second)
		defer cancel()
		// Waiting on the review-blocked person uses up the remaining margin.
		release, err := svc.store.AcquireCardDAVPersonOperation(ctx, person.ID)
		require.NoError(t, err)
		defer release()
		done := make(chan error, 1)
		go func() { done <- svc.publishByPolicy(ctx, book) }()
		synctest.Wait()
		time.Sleep(2 * time.Second)
		release()
		require.NoError(t, <-done)
		assert.Zero(t, remote.puts)
	})
	require.NoError(t, svc.publishByPolicy(t.Context(), book))
	assert.Equal(t, 1, remote.puts)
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
			ids, err := svc.store.ListCardDAVAutoPublishPersonIDsContext(t.Context(), book.AccountID)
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
				require.NoError(t, <-done)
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
				eligible, err := svc.store.CardDAVAutoPublishEligibleContext(t.Context(), book.ID, person.ID)
				require.NoError(t, err)
				assert.False(t, eligible)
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
	require.NoError(t, svc.publishByPolicy(ctx, book))
	assert.Zero(t, remote.puts)
	ids, err := svc.store.ListCardDAVPublicationPersonIDsContext(ctx, book.AccountID)
	require.NoError(t, err)
	assert.Empty(t, ids)
}

func TestPublishPolicyOnlyRunsForTargetConnection(t *testing.T) {
	ctx := t.Context()
	svc, remote, book := newPolicyService(t)
	setPublishPolicy(t, svc, book.ID, "all")
	policyPerson(t, svc.store, "Alice")
	account, _, err := svc.store.ReplaceCardDAVDiscoveryContext(ctx, store.CardDAVDiscoveryInput{
		ConnectionName: "work", BaseURL: "https://work.test", Username: "alice",
		PrincipalURL: "https://work.test/principal/", HomeURL: "https://work.test/books/",
		Books: []store.CardDAVDiscoveredBook{{CanonicalURL: "https://work.test/books/contacts/", CanCreate: new(true)}},
	})
	require.NoError(t, err)
	other := &policyRemote{memoryRemote: newMemoryRemote()}
	_, err = NewRemoteService(svc.store, other).ForConnection("work", account.ConnectionGeneration).Sync(ctx, SyncOptions{})
	require.NoError(t, err)
	assert.Zero(t, other.puts)
	assert.Zero(t, remote.puts)
}
