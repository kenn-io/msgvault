package beeper_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/beeper"
	"go.kenn.io/msgvault/internal/store"
)

func TestSavedContactAttachesImportedIMessageCloudUser(t *testing.T) {
	ctx := t.Context()
	assert := assert.New(t)
	require := require.New(t)
	st, ghost := beeper.ImportMergedIMessageCloudUser(t)
	person, err := st.CreateStandalonePersonContext(ctx, store.PersonCreateInput{Name: "Alex Example"})
	require.NoError(err)
	// person create refuses a number an imported sender already holds.
	point, err := st.AddPersonContactPointContext(ctx, person.ID, store.PersonContactPointInput{
		AddressKind: store.ContactAddressPhone, OriginalValue: "+12025550100",
		Envelope: store.ValueEnvelopeInput{Source: store.ProvenanceUser},
	})
	require.NoError(err)

	st.AttachSavedContacts(ctx)
	owner, err := st.PersonForParticipantsContext(ctx, []int64{ghost})
	require.NoError(err)
	require.NotNil(owner)
	assert.Equal(person.ID, owner.ID)

	require.NoError(st.SupersedePersonContactPointContext(ctx, person.ID, point.Envelope.ID, nil))
	owner, err = st.PersonForParticipantsContext(ctx, []int64{ghost})
	require.NoError(err)
	assert.Nil(owner)
}
