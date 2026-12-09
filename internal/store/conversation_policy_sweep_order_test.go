package store

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/conversationpolicy"
)

// A tier change locks person rows under the exclusive policy lock, and a
// sweep publication locks its work and person rows. The publication takes the
// shared policy lock first, so a tier change that starts while it holds those
// rows waits on the policy lock, not on a row the publication holds, and both
// complete.
func TestPostgresTierChangeWaitsForSweepPublicationPolicyLock(t *testing.T) {
	requirements := require.New(t)

	f := newPersonSweepApplyFixture(t, "policy-order", true)
	st := f.store
	if !st.IsPostgreSQL() {
		t.Skip("PostgreSQL row-lock ordering")
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	source, err := st.GetOrCreateSource("slack", "policy-order")
	requirements.NoError(err)
	room, err := st.EnsureConversation(ctx, source.ID, "policy-order", "Synthetic order room")
	requirements.NoError(err)
	requirements.NoError(st.SetConversationPolicyOverride(ctx, source.ID, "policy-order", conversationpolicy.Full))
	var participant int64
	requirements.NoError(st.DB().QueryRowContext(ctx, st.Rebind(`SELECT participant_id FROM person_participants WHERE person_id=?`), f.personID).Scan(&participant))
	requirements.NoError(st.EnsureConversationParticipant(room, participant, "member"))

	peer, err := OpenForTest(t.Context(), st.dbPath)
	requirements.NoError(err)
	defer func() { require.NoError(t, peer.Close()) }()
	peer.DB().SetMaxOpenConns(1)
	var peerPID int
	requirements.NoError(peer.DB().QueryRowContext(ctx, `SELECT pg_backend_pid()`).Scan(&peerPID))

	entered, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	defer once.Do(func() { close(release) })
	work := withPersonSweepApplyFailpoint(ctx, func(stage string) error {
		if stage == "locks" {
			close(entered)
			select {
			case <-release:
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		return nil
	})
	published := make(chan error, 1)
	go func() { _, err := st.ApplyPersonSweep(work, f.request); published <- err }()
	select {
	case <-entered:
	case err := <-published:
		requirements.NoError(err)
		requirements.FailNow("publication did not reach its locked stage")
	case <-ctx.Done():
		requirements.NoError(ctx.Err())
	}

	changed := make(chan error, 1)
	go func() {
		changed <- peer.SetConversationPolicyOverride(ctx, source.ID, "policy-order", conversationpolicy.Cold)
	}()
	// The tier change must block on the exclusive policy lock itself.
	var waiting string
	for waiting == "" {
		requirements.NoError(ctx.Err())
		requirements.NoError(st.DB().QueryRowContext(ctx, `SELECT COALESCE(MIN(query), '')
			FROM pg_stat_activity WHERE pid = $1 AND cardinality(pg_blocking_pids(pid)) > 0`, peerPID).Scan(&waiting))
	}
	requirements.Contains(waiting, "pg_advisory_xact_lock", "the tier change waits on the policy lock")

	once.Do(func() { close(release) })
	requirements.NoError(<-published)
	requirements.NoError(<-changed)
}
