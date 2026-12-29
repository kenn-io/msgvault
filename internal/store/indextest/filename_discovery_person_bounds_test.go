package indextest

import (
	"strconv"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/personscope/resolver"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil/storetest"
)

func TestFilenamePersonScopeBounds(t *testing.T) {
	for _, count := range []int{0, 64, 65} {
		t.Run(strconv.Itoa(count), func(t *testing.T) {
			assert := assert.New(t)
			require := require.New(t)

			f, id, members := storetest.FilenamePersonFixture(t, count)
			f.Store.DB().SetMaxOpenConns(1)
			ctx, release, err := f.Store.BeginReadSnapshotContext(t.Context())
			require.NoError(err)
			defer release()
			person, err := f.Store.FilenamePersonContext(ctx, id)
			if count == 65 {
				require.ErrorIs(err, store.ErrFilenameScopeTooLarge)
				assert.Nil(person)
				return
			}
			require.NoError(err)
			if count == 0 {
				assert.Empty(person.ParticipantIDs)
			} else {
				assert.Equal(members, person.ParticipantIDs)
			}
			assert.Equal("filename-scope-person", person.VCardUID)
			assert.Empty(person.CardDAVBindings)
			_, err = resolver.Resolve(ctx, filenamePersonAdapter{f.Store}, resolver.Reference{Kind: resolver.ReferencePerson, ID: id}, nil)
			if count == 0 {
				require.ErrorIs(err, resolver.ErrEmptyPopulation)
			} else {
				require.NoError(err)
			}
			_, err = f.Store.FilenamePersonContext(ctx, id+999)
			require.ErrorIs(err, store.ErrPersonNotFound)
		})
	}
}
