package whatsapp

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
)

func TestImportAttachesSavedOwnNumber(t *testing.T) {
	const typed = "+1 (202) 555-0143"
	for _, database := range []string{"android", "apple"} {
		t.Run(database, func(t *testing.T) {
			require := require.New(t)
			st := testutil.NewTestStore(t)
			person, err := st.CreateStandalonePersonContext(t.Context(), store.PersonCreateInput{
				Name: "Test Owner", Phones: []store.PersonCreateContact{{Value: "+12025550143"}},
			})
			require.NoError(err)
			var path string
			var opts ImportOptions
			if database == "android" {
				path, opts = createStoredMediaFixture(t)
			} else {
				path, opts = createAppleChatFixture(t), appleTestOptions()
				createAppleLIDFixture(t, filepath.Dir(path))
			}
			opts.Phone = typed
			_, err = NewImporter(st, nil).Import(t.Context(), path, opts)
			require.NoError(err)
			var id int64
			require.NoError(st.DB().QueryRowContext(t.Context(),
				st.Rebind(`SELECT id FROM participants WHERE phone_number = ?`), typed).Scan(&id))
			owner, err := st.PersonForParticipantsContext(t.Context(), []int64{id})
			require.NoError(err)
			require.NotNil(owner)
			assert.Equal(t, person.ID, owner.ID)
		})
	}
}

func TestImportAcceptsNonNormalizableOwnNumber(t *testing.T) {
	for _, typed := range []string{"+1 202 555 0143 mobile", "+123"} {
		for _, database := range []string{"android", "apple"} {
			t.Run(database+"/"+typed, func(t *testing.T) {
				require := require.New(t)
				st := testutil.NewTestStore(t)
				var path string
				var opts ImportOptions
				if database == "android" {
					path, opts = createStoredMediaFixture(t)
				} else {
					path, opts = createAppleChatFixture(t), appleTestOptions()
					createAppleLIDFixture(t, filepath.Dir(path))
				}
				opts.Phone = typed
				_, err := NewImporter(st, nil).Import(t.Context(), path, opts)
				require.NoError(err)
				var id int64
				require.NoError(st.DB().QueryRowContext(t.Context(),
					st.Rebind(`SELECT id FROM participants WHERE phone_number = ?`), typed).Scan(&id))
				var senderID int64
				require.NoError(st.DB().QueryRowContext(t.Context(),
					st.Rebind(`SELECT sender_id FROM messages WHERE is_from_me = TRUE LIMIT 1`)).Scan(&senderID))
				assert.Equal(t, id, senderID)
			})
		}
	}
}
