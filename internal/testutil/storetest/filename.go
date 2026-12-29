package storetest

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/filenamediscovery"
	"go.kenn.io/msgvault/internal/store"
)

func FilenameReady(tb testing.TB, s *store.Store) store.FilenameDiscoveryStatus {
	tb.Helper()
	// This is a fixture drain of bounded calls, never a production drain loop.
	for range 100 {
		batch, err := s.FilenameDiscoveryBatchContext(tb.Context())
		require.NoError(tb, err)
		assert.LessOrEqual(tb, batch.Processed, 500)
		if batch.Status.Phase == "ready" {
			return batch.Status
		}
		require.True(tb, batch.More)
	}
	require.FailNow(tb, "fixture never became ready within 100 bounded calls")
	return store.FilenameDiscoveryStatus{}
}

func FilenameCandidateFixture(t *testing.T, names []string) (*Fixture, []int64) {
	t.Helper()
	f := New(t)
	message := f.CreateMessage("filename-candidates")
	tx, err := f.Store.DB().BeginTx(t.Context(), nil)
	require.NoError(t, err)
	var ids []int64
	for _, name := range names {
		var id int64
		require.NoError(t, tx.QueryRowContext(t.Context(), f.Store.Rebind(`INSERT INTO attachments
			(message_id, filename, storage_path) VALUES(?,?, '') RETURNING id`), message, name).Scan(&id))
		ids = append(ids, id)
	}
	require.NoError(t, tx.Commit())
	FilenameReady(t, f.Store)
	return f, ids
}

func FilenameCandidates(t *testing.T, s *store.Store, raw string) store.FilenameCandidateSet {
	t.Helper()
	q, err := filenamediscovery.ParseQuery(raw)
	require.NoError(t, err)
	ctx, release, err := s.BeginReadSnapshotContext(t.Context())
	require.NoError(t, err)
	defer release()
	set, err := s.FilenameCandidatesContext(ctx, q, store.FilenameSuggestionScope{})
	require.NoError(t, err)
	assert.LessOrEqual(t, set.PostingRows, 2048)
	assert.LessOrEqual(t, len(set.IDs), 500)
	return set
}

func FilenamePersonFixture(t *testing.T, count int) (*Fixture, int64, []int64) {
	t.Helper()
	f := New(t)
	tx, err := f.Store.DB().BeginTx(t.Context(), nil)
	require.NoError(t, err)
	var person int64
	require.NoError(t, tx.QueryRowContext(t.Context(), `INSERT INTO persons(vcard_uid,display_name) VALUES('filename-scope-person','Scope Example') RETURNING id`).Scan(&person))
	var ids []int64
	for i := range count {
		var id int64
		require.NoError(t, tx.QueryRowContext(t.Context(), f.Store.Rebind(`INSERT INTO participants(email_address,display_name) VALUES(?,?) RETURNING id`), fmt.Sprintf("member%03d@example.test", i), "Member Example").Scan(&id))
		_, err := tx.ExecContext(t.Context(), f.Store.Rebind(`INSERT INTO person_participants(person_id,participant_id) VALUES(?,?)`), person, id)
		require.NoError(t, err)
		ids = append(ids, id)
	}
	require.NoError(t, tx.Commit())
	return f, person, ids
}
