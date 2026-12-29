package store_test

import (
	"fmt"
	"slices"
	"strconv"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/filenamediscovery"
	"go.kenn.io/msgvault/internal/personscope"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil/storetest"
)

// Duplicate posting rows still consume the work budget. A short seed omits
// typo streams, so these literal populations have exactly 21/22/23 rows.
func TestFilenameCandidatesPostingBudget(t *testing.T) {
	for _, total := range []int{21, 22, 23} {
		t.Run(strconv.Itoa(total), func(t *testing.T) {
			names := make([]string, 5)
			for i := range names {
				names[i] = "repa repb repc repd"
				if i < total-20 {
					names[i] += " repe"
				}
				names[i] += ".pdf"
			}
			f, ids := storetest.FilenameCandidateFixture(t, names)
			f.Store.SetFilenameCandidateLimitsForTest(6, 22, 2)
			f.Store.DB().SetMaxOpenConns(1)
			set := storetest.FilenameCandidates(t, f.Store, "rep")
			assert.Equal(t, min(total, 22), set.PostingRows)
			assert.ElementsMatch(t, ids, set.IDs, "posting duplicates never enlarge the authority set")
			assert.Equal(t, total >= 22, set.CandidateLimitReached,
				"an exact-cap full terminal page may conservatively remain incomplete")
		})
	}
}

func TestFilenameCandidatesDistinctBudget(t *testing.T) {
	for _, total := range []int{5, 6, 7} {
		t.Run(strconv.Itoa(total), func(t *testing.T) {
			assert := assert.New(t)

			names := make([]string, total)
			for i := range names {
				names[i] = "rep.pdf"
			}
			f, ids := storetest.FilenameCandidateFixture(t, names)
			f.Store.SetFilenameCandidateLimitsForTest(6, 22, 2)
			set := storetest.FilenameCandidates(t, f.Store, "rep.pdf")
			newest := slices.Clone(ids[max(total-6, 0):])
			slices.Reverse(newest)
			assert.Equal(newest, set.IDs, "equal-rank candidates are newest first")
			assert.Equal(total > 6, set.CandidateLimitReached)
			assert.Equal(2*total, set.PostingRows,
				"full-name and seed-exact duplicates are charged, including after the candidate cap")
		})
	}
}

func TestFilenameCandidatesDuplicateTypoStreams(t *testing.T) {
	names := make([]string, 5)
	for i := range names {
		names[i] = "report.pdf"
	}
	f, ids := storetest.FilenameCandidateFixture(t, names)
	f.Store.SetFilenameCandidateLimitsForTest(6, 22, 2)
	set := storetest.FilenameCandidates(t, f.Store, "report.pdf")
	assert.ElementsMatch(t, ids, set.IDs)
	assert.Equal(t, 22, set.PostingRows)
	assert.True(t, set.CandidateLimitReached, "deletion-posting duplicates cannot be free or imply exhausted ranges")
}

func TestFilenameCandidatesFullExactBeforeDensePrefix(t *testing.T) {
	assert := assert.New(t)

	names := make([]string, 9)
	for i := range 8 {
		names[i+1] = "reportmany.pdf"
	}
	names[0] = "report.pdf"
	f, ids := storetest.FilenameCandidateFixture(t, names)
	f.Store.SetFilenameCandidateLimitsForTest(6, 22, 2)
	set := storetest.FilenameCandidates(t, f.Store, "report.pdf")
	require.Len(t, set.IDs, 6)
	assert.Equal(ids[0], set.IDs[0])
	assert.True(set.CandidateLimitReached)
	empty := storetest.FilenameCandidates(t, f.Store, "zzz")
	assert.Empty(empty.IDs)
	assert.Zero(empty.PostingRows)
	assert.False(empty.CandidateLimitReached)
}

// Hidden messages never occupy the candidate pool, though their postings
// still consume physical work. Exhausted streams prove the result complete.
func TestFilenameCandidatesSkipHiddenMessages(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)

	names := make([]string, 8)
	for i := range names {
		names[i] = "rep.pdf"
	}
	f, ids := storetest.FilenameCandidateFixture(t, names)
	f.Store.SetFilenameCandidateLimitsForTest(6, 22, 2)
	_, err := f.Store.DB().ExecContext(t.Context(), `UPDATE messages SET deleted_at=CURRENT_TIMESTAMP`)
	require.NoError(err)
	set := storetest.FilenameCandidates(t, f.Store, "rep.pdf")
	assert.Empty(set.IDs)
	assert.Equal(16, set.PostingRows, "full-name and seed-exact postings are charged")
	assert.False(set.CandidateLimitReached)
	visible := f.CreateMessage("visible")
	var id int64
	require.NoError(f.Store.DB().QueryRowContext(t.Context(), f.Store.Rebind(`INSERT INTO attachments(message_id,filename,storage_path) VALUES(?,'rep.pdf','') RETURNING id`), visible).Scan(&id))
	// Drain the journal events for the hidden attachments ahead of the insert.
	drained := false
	for range 10 {
		batch, err := f.Store.FilenameDiscoveryBatchContext(t.Context())
		require.NoError(err)
		if drained = !batch.More; drained {
			break
		}
	}
	require.True(drained)
	assert.Equal([]int64{id}, storetest.FilenameCandidates(t, f.Store, "rep.pdf").IDs)
	assert.NotContains(ids, id)
}

// A person's older file stays reachable behind more than a candidate pool of
// newer matches from other people, because scope filters apply at admission.
func TestFilenameCandidatesScopedAdmission(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)

	f, _, members := storetest.FilenamePersonFixture(t, 1)
	f.Store.SetFilenameCandidateLimitsForTest(6, 22, 2)
	var mine int64
	tx, err := f.Store.DB().BeginTx(t.Context(), nil)
	require.NoError(err)
	var message int64
	require.NoError(tx.QueryRowContext(t.Context(), f.Store.Rebind(`INSERT INTO messages(source_id,conversation_id,source_message_id,message_type) VALUES(?,?,'mine','email') RETURNING id`), f.Source.ID, f.ConvID).Scan(&message))
	_, err = tx.ExecContext(t.Context(), f.Store.Rebind(`INSERT INTO message_recipients(message_id,participant_id,recipient_type,email_address) VALUES(?,?,'to','member@example.test')`), message, members[0])
	require.NoError(err)
	require.NoError(tx.QueryRowContext(t.Context(), f.Store.Rebind(`INSERT INTO attachments(message_id,filename,storage_path) VALUES(?,'report final.pdf','') RETURNING id`), message).Scan(&mine))
	require.NoError(tx.Commit())
	other := f.CreateMessage("other")
	tx, err = f.Store.DB().BeginTx(t.Context(), nil)
	require.NoError(err)
	for i := range 8 {
		_, err := tx.ExecContext(t.Context(), f.Store.Rebind(`INSERT INTO attachments(message_id,filename,storage_path) VALUES(?,?,'')`), other, fmt.Sprintf("report %d.pdf", i))
		require.NoError(err)
	}
	require.NoError(tx.Commit())
	storetest.FilenameReady(t, f.Store)
	q, err := filenamediscovery.ParseQuery("report")
	require.NoError(err)
	unscoped, err := f.Store.FilenameCandidatesContext(t.Context(), q, store.FilenameSuggestionScope{})
	require.NoError(err)
	assert.True(unscoped.CandidateLimitReached)
	assert.Equal(22, unscoped.PostingRows)
	assert.Len(unscoped.IDs, 6)
	assert.NotContains(unscoped.IDs, mine, "the unscoped pool holds the 6 newest matches")
	scope := personscope.Scope{ParticipantIDs: members, Directions: []personscope.Direction{personscope.ToPerson}}
	scoped, err := f.Store.FilenameCandidatesContext(t.Context(), q, store.FilenameSuggestionScope{Person: &scope})
	require.NoError(err)
	assert.Equal([]int64{mine}, scoped.IDs)
	assert.False(scoped.CandidateLimitReached)
	assert.Equal(63, scoped.PostingRows, "9 seed-exact rows plus six deletion-key streams over the same 9 tokens")
}

// Two messages and two participants fill the four-edge budget. A duplicate
// envelope is free, but a new role must reject the entire result.
func TestFilenamePersonScopeProvenanceBudget(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)

	f, _, members := storetest.FilenamePersonFixture(t, 2)
	f.Store.SetFilenameProvenanceLimitForTest(4)
	scope := personscope.Scope{ParticipantIDs: members, Directions: []personscope.Direction{personscope.ToPerson}}
	var ids, messages []int64
	tx, err := f.Store.DB().BeginTx(t.Context(), nil)
	require.NoError(err)
	for i := range 2 {
		// Real archive rows use one synthetic conversation/source and actual FK roots.
		var message, id int64
		require.NoError(tx.QueryRowContext(t.Context(), f.Store.Rebind(`INSERT INTO messages(source_id,conversation_id,source_message_id,message_type) VALUES(?,?,?,'email') RETURNING id`), f.Source.ID, f.ConvID, fmt.Sprintf("provenance-%d", i)).Scan(&message))
		require.NoError(tx.QueryRowContext(t.Context(), f.Store.Rebind(`INSERT INTO attachments(message_id,filename,storage_path) VALUES(?,'report.pdf','') RETURNING id`), message).Scan(&id))
		ids = append(ids, id)
		messages = append(messages, message)
		for _, member := range members {
			_, err = tx.ExecContext(t.Context(), f.Store.Rebind(`INSERT INTO message_recipients(message_id,participant_id,recipient_type,email_address) VALUES(?,?,'to','alias@example.test')`), message, member)
			require.NoError(err)
		}
	}
	// Same role/participant/message but another envelope is an observation, not
	// an additional provenance tuple.
	_, err = tx.ExecContext(t.Context(), f.Store.Rebind(`INSERT INTO message_recipients(message_id,participant_id,recipient_type,email_address) VALUES(?,?,'to','other-alias@example.test')`), messages[0], members[0])
	require.NoError(err)
	require.NoError(tx.Commit())
	rows, err := f.Store.FilenameSuggestionRowsContext(t.Context(), ids, store.FilenameSuggestionScope{Person: &scope})
	require.NoError(err)
	require.Len(rows, 2)
	for _, row := range rows {
		require.NotNil(row.PersonProvenance)
		assert.Equal(members, row.PersonProvenance.ParticipantIDs)
		assert.Equal([]personscope.Role{personscope.RoleTo}, row.PersonProvenance.Roles)
	}
	// Sender plus envelope-from is still exactly ONE additional role tuple.
	_, err = f.Store.DB().ExecContext(t.Context(), f.Store.Rebind(`UPDATE messages SET sender_id=? WHERE id=?`), members[0], messages[0])
	require.NoError(err)
	_, err = f.Store.DB().ExecContext(t.Context(), f.Store.Rebind(`INSERT INTO message_recipients(message_id,participant_id,recipient_type,email_address) VALUES(?,?,'from','member000@example.test')`), messages[0], members[0])
	require.NoError(err)
	overflow, err := f.Store.FilenameSuggestionRowsContext(t.Context(), ids, store.FilenameSuggestionScope{Person: &scope})
	require.ErrorIs(err, store.ErrFilenameScopeTooLarge)
	assert.Nil(overflow, "no partial authority rows on provenance overflow")
}
