package storerecords_test

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/sourcescope"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil/storetest"
)

func TestCollection_CRUD(t *testing.T) {
	require := require.New(t)
	f := storetest.New(t)
	st := f.Store

	src2, err := st.GetOrCreateSource("mbox", "backup@example.com")
	require.NoError(err, "GetOrCreateSource")

	// Create
	coll, err := st.CreateCollectionContext(t.Context(), "work", "Work emails", []int64{f.Source.ID, src2.ID})
	require.NoError(err, "CreateCollection")
	require.Equal("work", coll.Name)

	// List — includes the auto-created "All" collection plus "work"
	list, err := st.ListCollectionsContext(t.Context())
	require.NoError(err, "ListCollections")
	require.Len(list, 2)
	// Find "work" in the list and verify its sources.
	var workColl *store.CollectionWithSources
	for _, c := range list {
		if c.Name == "work" {
			workColl = c
			break
		}
	}
	require.NotNil(workColl, "expected 'work' collection in list")
	require.Len(workColl.SourceIDs, 2)

	// Get by name
	got, err := st.GetCollectionByNameContext(t.Context(), "work")
	require.NoError(err, "GetCollectionByName")
	require.Equal("work", got.Name)

	// Not found
	_, err = st.GetCollectionByNameContext(t.Context(), "nonexistent")
	require.ErrorIs(err, store.ErrCollectionNotFound)

	// Duplicate name rejected
	_, err = st.CreateCollectionContext(t.Context(), "work", "", []int64{f.Source.ID})
	require.ErrorIs(err, store.ErrCollectionExists, "expected error for duplicate name")

	// Remove source
	err = st.RemoveSourcesFromCollectionContext(t.Context(), "work", []int64{src2.ID})
	require.NoError(err, "RemoveSourcesFromCollection")
	got, err = st.GetCollectionByNameContext(t.Context(), "work")
	require.NoError(err, "GetCollectionByName after remove")
	require.Len(got.SourceIDs, 1)

	// Add source back
	err = st.AddSourcesToCollectionContext(t.Context(), "work", []int64{src2.ID})
	require.NoError(err, "AddSourcesToCollection")
	got, err = st.GetCollectionByNameContext(t.Context(), "work")
	require.NoError(err, "GetCollectionByName after add")
	require.Len(got.SourceIDs, 2)

	// Delete
	err = st.DeleteCollectionContext(t.Context(), "work")
	require.NoError(err, "DeleteCollection")
	_, err = st.GetCollectionByNameContext(t.Context(), "work")
	require.ErrorIs(err, store.ErrCollectionNotFound)
}

func TestCollection_DefaultAll(t *testing.T) {
	require := require.New(t)
	f := storetest.New(t)
	st := f.Store

	err := st.EnsureDefaultCollectionContext(t.Context())
	require.NoError(err, "EnsureDefaultCollection")

	coll, err := st.GetCollectionByNameContext(t.Context(), "All")
	require.NoError(err, "GetCollectionByName All")
	require.Equal("All", coll.Name)
	// Should include the fixture's source
	require.NotEmpty(coll.SourceIDs, "All collection should have at least 1 source")

	// Idempotent
	err = st.EnsureDefaultCollectionContext(t.Context())
	require.NoError(err, "EnsureDefaultCollection (2nd call)")
}

func TestCollection_Validation(t *testing.T) {
	f := storetest.New(t)
	st := f.Store

	t.Run("empty name rejected", func(t *testing.T) {
		_, err := st.CreateCollectionContext(t.Context(), "", "", []int64{f.Source.ID})
		require.Error(t, err, "expected error for empty name")
	})

	t.Run("zero sources rejected", func(t *testing.T) {
		_, err := st.CreateCollectionContext(t.Context(), "empty", "", nil)
		require.Error(t, err, "expected error for zero sources")
	})

	t.Run("nonexistent source rejected", func(t *testing.T) {
		_, err := st.CreateCollectionContext(t.Context(), "bad", "", []int64{99999})
		require.Error(t, err, "expected error for nonexistent source")
	})

	t.Run("delete nonexistent returns error", func(t *testing.T) {
		err := st.DeleteCollectionContext(t.Context(), "nonexistent")
		require.ErrorIs(t, err, store.ErrCollectionNotFound)
	})
}

func TestCollection_Idempotent(t *testing.T) {
	f := storetest.New(t)
	st := f.Store

	_, err := st.CreateCollectionContext(t.Context(), "idem", "", []int64{f.Source.ID})
	require.NoError(t, err, "CreateCollection")

	t.Run("add same source twice is no-op", func(t *testing.T) {
		err := st.AddSourcesToCollectionContext(t.Context(), "idem", []int64{f.Source.ID})
		require.NoError(t, err, "AddSourcesToCollection (dupe)")
		coll, err := st.GetCollectionByNameContext(t.Context(), "idem")
		require.NoError(t, err, "GetCollectionByName")
		require.Len(t, coll.SourceIDs, 1)
	})

	t.Run("remove absent source is no-op", func(t *testing.T) {
		src2, err := st.GetOrCreateSource("mbox", "other@example.com")
		require.NoError(t, err, "GetOrCreateSource")
		err = st.RemoveSourcesFromCollectionContext(t.Context(), "idem", []int64{src2.ID})
		require.NoError(t, err, "RemoveSourcesFromCollection (absent)")
	})
}

// TestCollection_DefaultAllIsImmutable verifies that explicit
// add/remove/delete on the auto-managed "All" collection are rejected
// with ErrCollectionImmutable. Otherwise the next EnsureDefaultCollection
// call would silently revert the change, surprising the user.
func TestCollection_DefaultAllIsImmutable(t *testing.T) {
	require :=
		require.
			New(t)

	assert := assert.New(t)
	f := storetest.New(t)
	st := f.Store
	require.NoError(
		st.EnsureDefaultCollectionContext(t.Context()), "EnsureDefaultCollection")

	require.ErrorIs(st.AddSourcesToCollectionContext(t.Context(), "All", []int64{f.Source.ID}), store.ErrCollectionImmutable,
		"AddSourcesToCollection(All)")
	require.ErrorIs(st.RemoveSourcesFromCollectionContext(t.Context(), "All", []int64{f.Source.ID}), store.ErrCollectionImmutable,
		"RemoveSourcesFromCollection(All)")
	assert.ErrorIs(st.DeleteCollectionContext(t.Context(), "All"), store.ErrCollectionImmutable,
		"DeleteCollection(All)")
}

func TestCollection_DefaultAllIncremental(t *testing.T) {
	require := require.New(t)
	f := storetest.New(t)
	st := f.Store

	require.NoError(st.EnsureDefaultCollectionContext(t.Context()), "EnsureDefaultCollection 1")
	coll, err := st.GetCollectionByNameContext(t.Context(), "All")
	require.NoError(err, "GetCollectionByName")
	initialCount := len(coll.SourceIDs)

	_, err = st.GetOrCreateSource("mbox", "new@example.com")
	require.NoError(err, "GetOrCreateSource")

	require.NoError(st.EnsureDefaultCollectionContext(t.Context()), "EnsureDefaultCollection 2")
	coll, err = st.GetCollectionByNameContext(t.Context(), "All")
	require.NoError(err, "GetCollectionByName after add")
	assert.Len(t, coll.SourceIDs, initialCount+1)
}

func TestCollectionSourceIDs(t *testing.T) {
	require := require.New(t)
	f := storetest.New(t)
	st := f.Store
	other, err := st.GetOrCreateSource("imap", "other@example.test")
	require.NoError(err)
	_, err = st.CreateCollectionContext(t.Context(), "work", "", []int64{f.Source.ID})
	require.NoError(err)
	ids, err := st.GetCollectionSourceIDsContext(t.Context(), "work")
	require.NoError(err)
	require.Equal([]int64{f.Source.ID}, ids)
	require.NoError(st.AddSourcesToCollectionContext(t.Context(), "work", []int64{other.ID}))
	ids, err = st.GetCollectionSourceIDsContext(sourcescope.WithSourceIDs(t.Context(), []int64{other.ID}), "work")
	require.NoError(err)
	require.Equal([]int64{other.ID}, ids)
	require.NoError(st.RemoveSourcesFromCollectionContext(t.Context(), "work", []int64{f.Source.ID, other.ID}))
	ids, err = st.GetCollectionSourceIDsContext(t.Context(), "work")
	require.NoError(err)
	require.NotNil(ids)
	require.Empty(ids)
	_, err = st.GetCollectionSourceIDsContext(sourcescope.WithSourceIDs(t.Context(), []int64{other.ID}), "work")
	require.ErrorIs(err, store.ErrCollectionNotFound)
	_, err = st.GetCollectionSourceIDsContext(t.Context(), "missing")
	require.ErrorIs(err, store.ErrCollectionNotFound)
}

func TestCollection_Rename(t *testing.T) {
	f := storetest.New(t)
	st := f.Store
	other, err := st.GetOrCreateSource("mbox", "other@example.test")
	require.NoError(t, err)
	team, err := st.CreateCollectionContext(t.Context(), "..", "Team mail", []int64{f.Source.ID, other.ID})
	require.NoError(t, err)
	_, err = st.CreateCollectionContext(t.Context(), "Work", "Work mail", []int64{other.ID})
	require.NoError(t, err)
	created := time.Date(2001, 2, 3, 4, 5, 6, 0, time.UTC)
	_, err = st.DB().ExecContext(t.Context(), st.Rebind(`UPDATE collections SET created_at = ? WHERE id = ?`), created, team.ID)
	require.NoError(t, err)
	want, err := st.ListCollectionsContext(t.Context())
	require.NoError(t, err)
	for _, c := range want {
		if c.ID == team.ID {
			require.Equal(t, created, c.CreatedAt.UTC())
			c.Name = "Team"
		}
	}

	require.NoError(t, st.RenameCollectionContext(t.Context(), "..", " Team "))
	before, err := st.ListCollectionsContext(t.Context())
	require.NoError(t, err)
	require.ElementsMatch(t, want, before)
	_, err = st.GetCollectionByNameContext(t.Context(), "..")
	require.ErrorIs(t, err, store.ErrCollectionNotFound)

	for _, tc := range []struct {
		name, newName string
		want          error
	}{
		{"Team", " ", store.ErrCollectionNameRequired},
		{"Team", "Work", store.ErrCollectionExists},
		{"Team", " Team ", store.ErrCollectionExists},
		{"Missing", "Missing", store.ErrCollectionNotFound},
		{"Missing", "Archive", store.ErrCollectionNotFound},
		{"All", "Archive", store.ErrCollectionImmutable},
		{"Team", " All ", store.ErrCollectionExists},
	} {
		err := st.RenameCollectionContext(t.Context(), tc.name, tc.newName)
		require.ErrorIs(t, err, tc.want, "%q to %q", tc.name, tc.newName)
	}
	after, err := st.ListCollectionsContext(t.Context())
	require.NoError(t, err)
	assert.Equal(t, before, after)
}
