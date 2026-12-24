package store_test

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/mime"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil/storetest"
)

func TestSavedContactPhone(t *testing.T) {
	f := storetest.New(t)
	ctx := t.Context()
	const phone = "+12025550143"
	person, err := f.Store.CreateStandalonePersonContext(ctx, store.PersonCreateInput{Name: "Dana Kim", Phones: []store.PersonCreateContact{{Value: phone}}})
	require.NoError(t, err)
	id, err := f.Store.EnsureParticipantByPhone(ctx, phone, "Dana", "imessage")
	require.NoError(t, err)
	assertSavedOwner(t, f.Store, id, person.ID)
}

func assertSavedOwner(t *testing.T, st *store.Store, id, owner int64) {
	t.Helper()
	p, err := st.PersonForParticipantsContext(t.Context(), []int64{id})
	require.NoError(t, err)
	require.NotNil(t, p)
	assert.Equal(t, owner, p.ID)
}

func TestSavedContactUnmatched(t *testing.T) {
	for _, scenario := range []string{"shared", "referenced", "removed", "short"} {
		t.Run(scenario, func(t *testing.T) {
			f := storetest.New(t)
			ctx := t.Context()
			phone := "+12025550143"
			p, err := f.Store.CreateStandalonePersonContext(ctx, store.PersonCreateInput{Name: "Dana Kim"})
			require.NoError(t, err)
			envelope := store.ValueEnvelopeInput{Source: store.ProvenanceUser}
			if scenario == "referenced" {
				ref := "example-import"
				envelope = store.ValueEnvelopeInput{Source: store.ProvenanceEnrichment, SourceRef: &ref}
			}
			point, err := f.Store.AddPersonContactPointContext(ctx, p.ID, store.PersonContactPointInput{AddressKind: store.ContactAddressPhone, OriginalValue: phone, Envelope: envelope})
			require.NoError(t, err)
			switch scenario {
			case "shared":
				curatedContact(f, store.ContactAddressPhone, phone)
			case "removed":
				require.NoError(t, f.Store.SupersedePersonContactPointContext(ctx, p.ID, point.Envelope.ID, nil))
			case "short":
				phone = "+123"
			}
			id, err := f.Store.EnsurePhoneParticipantContext(ctx, phone, "Dana")
			require.NoError(t, err)
			owner, err := f.Store.PersonForParticipantsContext(ctx, []int64{id})
			require.NoError(t, err)
			assert.Nil(t, owner)
		})
	}
}

func TestSavedContactPromote(t *testing.T) {
	f := storetest.New(t)
	ctx := t.Context()
	const email = "dana@example.com"
	id, err := f.Store.EnsureParticipantContext(ctx, email, "Dana", "example.com")
	require.NoError(t, err)
	owner := curatedContact(f, store.ContactAddressEmail, email)
	name := "New Name"
	p, created, err := f.Store.CreatePersonFromParticipantWithDisplayNameContext(ctx, id, &name)
	require.NoError(t, err)
	assert.False(t, created)
	assert.Equal(t, owner, p.ID)
	require.NotNil(t, p.DisplayName)
	assert.Equal(t, "Existing Example", *p.DisplayName)
	assertSavedOwner(t, f.Store, id, owner)
}

func TestSavedContactEmail(t *testing.T) {
	f := storetest.New(t)
	st := f.Store
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	p, err := st.CreateStandalonePersonContext(ctx, store.PersonCreateInput{Name: "Dana Kim"})
	require.NoError(t, err)
	const email = "DANA@example.com"
	_, err = st.AddPersonContactPointContext(ctx, p.ID, store.PersonContactPointInput{AddressKind: store.ContactAddressEmail, OriginalValue: strings.ToLower(email), Envelope: store.ValueEnvelopeInput{Source: store.ProvenanceEnrichment}})
	require.NoError(t, err)
	batch, err := st.EnsureParticipantsBatch(ctx, []mime.Address{{Email: email, Domain: "example.com"}})
	require.NoError(t, err)
	assertSavedOwner(t, st, batch[email], p.ID)

	source, err := st.GetOrCreateSource("email", "archive@example.com")
	require.NoError(t, err)
	conversation, err := st.EnsureConversationWithType(source.ID, "thread", "email_thread", "Saved contacts")
	require.NoError(t, err)
	emails := []string{"ALEX@example.com", "BOB@example.com"}
	owners := make([]int64, len(emails))
	for i, address := range emails {
		owners[i] = curatedContact(f, store.ContactAddressEmail, strings.ToLower(address))
	}
	var wg sync.WaitGroup
	for i, address := range emails {
		persist := func() {
			var id int64
			_, err := st.PersistMessageWithParticipantsContext(ctx, []store.ParticipantPersistData{{EmailAddress: address, Domain: "example.com"}}, func(ids []int64) *store.MessagePersistData {
				id = ids[0]
				return &store.MessagePersistData{Message: &store.Message{SourceID: source.ID, SourceMessageID: address, ConversationID: conversation, MessageType: "email"}}
			})
			if assert.NoError(t, err) {
				person, err := st.PersonForParticipantsContext(ctx, []int64{id})
				if assert.NoError(t, err) && assert.NotNil(t, person) {
					assert.Equal(t, owners[i], person.ID)
				}
			}
		}
		if st.IsPostgreSQL() {
			wg.Go(persist)
		} else {
			persist()
		}
	}
	wg.Wait()
}
