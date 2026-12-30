package carddavrepo_test

import (
	"bytes"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/store/carddavrecord"
	"go.kenn.io/msgvault/internal/store/carddavrepo"
	"go.kenn.io/msgvault/internal/testutil/carddavfixture"
)

func TestCardDAVConflictSafeReadModelsUseCompactHeadersAndExactBaseFence(t *testing.T) {
	tests := []struct {
		name          string
		mutate        func(*testing.T, *store.Store, *carddavrecord.Resource, *carddavrecord.Conflict)
		baseAvailable bool
	}{
		{name: "exact tuple", baseAvailable: true},
		{name: "wrong revision", mutate: func(t *testing.T, st *store.Store, mapping *carddavrecord.Resource, _ *carddavrecord.Conflict) {
			t.Helper()
			_, err := st.DB().ExecContext(t.Context(), st.Rebind(`UPDATE carddav_resources SET mapping_revision = mapping_revision + 1 WHERE id = ?`), mapping.ID)
			require.NoError(t, err)
		}},
		{name: "wrong semantic hash", mutate: func(t *testing.T, st *store.Store, mapping *carddavrecord.Resource, _ *carddavrecord.Conflict) {
			t.Helper()
			_, err := st.DB().ExecContext(t.Context(), st.Rebind(`UPDATE carddav_resources SET remote_semantic_hash = ? WHERE id = ?`), "different", mapping.ID)
			require.NoError(t, err)
		}},
		{name: "wrong etag", mutate: func(t *testing.T, st *store.Store, mapping *carddavrecord.Resource, _ *carddavrecord.Conflict) {
			t.Helper()
			_, err := st.DB().ExecContext(t.Context(), st.Rebind(`UPDATE carddav_resources SET remote_etag = ? WHERE id = ?`), `"different"`, mapping.ID)
			require.NoError(t, err)
		}},
		{name: "missing mapping", mutate: func(t *testing.T, st *store.Store, mapping *carddavrecord.Resource, _ *carddavrecord.Conflict) {
			t.Helper()
			_, err := st.DB().ExecContext(t.Context(), st.Rebind(`DELETE FROM carddav_resources WHERE id = ?`), mapping.ID)
			require.NoError(t, err)
		}},
		{name: "resolved and remapped", mutate: func(t *testing.T, st *store.Store, mapping *carddavrecord.Resource, conflict *carddavrecord.Conflict) {
			t.Helper()
			_, err := st.DB().ExecContext(t.Context(), st.Rebind(`UPDATE carddav_conflicts SET status = 'resolved', resolution = 'keep_local', resolved_at = CURRENT_TIMESTAMP WHERE id = ?`), conflict.ID)
			require.NoError(t, err)
			_, err = st.DB().ExecContext(t.Context(), st.Rebind(`UPDATE carddav_resources SET mapping_revision = mapping_revision + 1 WHERE id = ?`), mapping.ID)
			require.NoError(t, err)
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require := require.New(t)
			assert := assert.New(t)
			st, _, book, mapping := carddavfixture.SeededConflictMapping(t)
			capture := carddavfixture.ConflictCapture(mapping)
			capture.LocalBody = append(capture.LocalBody, bytes.Repeat([]byte("private-local-body"), 1024)...)
			capture.RemoteBody = append(capture.RemoteBody, bytes.Repeat([]byte("private-remote-body"), 1024)...)
			conflict, err := st.RecordCardDAVConflictContext(t.Context(), capture)
			require.NoError(err)

			headers, err := carddavrepo.New(st.Core()).ListConflictHeaders(t.Context())
			require.NoError(err)
			require.Len(headers, 1)
			assert.Equal(conflict.ID, headers[0].ID)
			assert.Equal(book.DisplayName, headers[0].AddressBookName)

			if tt.mutate != nil {
				tt.mutate(t, st, mapping, conflict)
			}
			detail, err := carddavrepo.New(st.Core()).GetConflictDetailSource(t.Context(), conflict.ID)
			require.NoError(err)
			assert.Equal(capture.LocalBody, detail.LocalBody)
			assert.Equal(capture.RemoteBody, detail.RemoteBody)
			assert.Equal(tt.baseAvailable, detail.BaseAvailable)
			if tt.baseAvailable {
				assert.Equal(mapping.RemoteBody, detail.BaseBody)
			} else {
				assert.Empty(detail.BaseBody)
			}
		})
	}
}

func TestCardDAVResolvedConflictSweepKeepsThirtyDayAuditWindow(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)

	st, _, _, mapping := carddavfixture.SeededConflictMapping(t)
	capture := carddavfixture.ConflictCapture(mapping)
	conflict, err := st.RecordCardDAVConflictContext(t.Context(), capture)
	require.NoError(err)
	retained := carddavfixture.RetainedRemote(mapping.Href, capture.RemoteETag, capture.RemoteBody)
	resolved, err := st.ResolveCardDAVConflictRemoteContext(t.Context(), store.CardDAVConflictRemoteResolution{
		ConflictID: conflict.ID, ExpectedMappingRevision: conflict.MappingRevision, Remote: retained,
	})
	require.NoError(err)
	require.NotNil(resolved.ResolvedAt)

	removed, err := carddavrepo.New(st.Core()).SweepResolvedConflicts(t.Context(), resolved.ResolvedAt.Add(30*24*time.Hour))
	require.NoError(err)
	assert.Equal(int64(0), removed)
	removed, err = carddavrepo.New(st.Core()).SweepResolvedConflicts(t.Context(), resolved.ResolvedAt.Add(30*24*time.Hour+time.Second))
	require.NoError(err)
	assert.Equal(int64(1), removed)
}
