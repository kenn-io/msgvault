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

// An enrichment result commit locks enrichment authority, person and work
// rows before it writes facts. It takes the shared policy lock first, so a
// tier change that rewrites the same person's facts waits on the policy lock
// instead of on those rows, and both complete.
func TestPostgresTierChangeWaitsForEnrichmentResultPolicyLock(t *testing.T) {
	requirements := require.New(t)

	f := newEnrichmentResultFixture(t)
	st := f.store
	if !st.IsPostgreSQL() {
		t.Skip("PostgreSQL row-lock ordering")
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	participant, err := st.EnsureParticipant("enrichment-order@example.test", "Enrichment Order", "example.test")
	requirements.NoError(err)
	_, err = st.DB().ExecContext(ctx, st.Rebind(`INSERT INTO person_participants(person_id,participant_id) VALUES(?,?)`), f.person.ID, participant)
	requirements.NoError(err)
	source, err := st.GetOrCreateSource("slack", "enrichment-order")
	requirements.NoError(err)
	room, err := st.EnsureConversation(ctx, source.ID, "enrichment-order", "Synthetic order room")
	requirements.NoError(err)
	requirements.NoError(st.SetConversationPolicyOverride(ctx, source.ID, "enrichment-order", conversationpolicy.Full))
	requirements.NoError(st.EnsureConversationParticipant(room, participant, "member"))

	peer, err := OpenForTest(t.Context(), st.dbPath)
	requirements.NoError(err)
	defer func() { require.NoError(t, peer.Close()) }()
	peer.DB().SetMaxOpenConns(1)
	var peerPID int
	requirements.NoError(peer.DB().QueryRowContext(ctx, `SELECT pg_backend_pid()`).Scan(&peerPID))

	reached, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	defer once.Do(func() { close(release) })
	SetPersonEnrichmentTxBarrierForTest(st, func(phase string) {
		if phase == "result_before_authority_lock" {
			close(reached)
			<-release
		}
	})
	committed := make(chan error, 1)
	go func() { _, err := st.CommitEnrichmentClaims(ctx, f.commit); committed <- err }()
	select {
	case <-reached:
	case err := <-committed:
		requirements.NoError(err)
		requirements.FailNow("the result commit did not reach its authority gate")
	case <-ctx.Done():
		requirements.NoError(ctx.Err())
	}

	changed := make(chan error, 1)
	go func() {
		changed <- peer.SetConversationPolicyOverride(ctx, source.ID, "enrichment-order", conversationpolicy.Cold)
	}()
	var waiting string
	for waiting == "" {
		select {
		case err := <-changed:
			requirements.NoError(err)
			requirements.FailNow("the tier change finished without waiting for the result commit")
		default:
		}
		requirements.NoError(ctx.Err())
		requirements.NoError(st.DB().QueryRowContext(ctx, `SELECT COALESCE(MIN(query), '')
			FROM pg_stat_activity WHERE pid = $1 AND cardinality(pg_blocking_pids(pid)) > 0`, peerPID).Scan(&waiting))
	}
	requirements.Contains(waiting, "pg_advisory_xact_lock", "the tier change waits on the policy lock")

	once.Do(func() { close(release) })
	requirements.NoError(<-committed)
	requirements.NoError(<-changed)
}

// A tier change only queues its rooms' people, so it never waits on a
// definition change. The people rebuild that follows takes the attribute
// definition lock before any person row, the order definition activation and
// fact commits use, so it waits on that lock without holding the person's row.
func TestPostgresPolicyPeopleRebuildLocksDefinitionsBeforePeople(t *testing.T) {
	requirements := require.New(t)

	s, person, source, _, _ := policyFactFixture(t)
	if !s.IsPostgreSQL() {
		t.Skip("PostgreSQL lock ordering")
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	holder, err := s.DB().BeginTx(ctx, nil)
	requirements.NoError(err)
	defer func() { _ = holder.Rollback() }()
	var holderPID int
	requirements.NoError(holder.QueryRowContext(ctx, `SELECT pg_backend_pid()`).Scan(&holderPID))
	_, err = holder.ExecContext(ctx, `LOCK TABLE attribute_definitions IN EXCLUSIVE MODE`)
	requirements.NoError(err)

	peer, err := OpenForTest(t.Context(), s.dbPath)
	requirements.NoError(err)
	defer func() { require.NoError(t, peer.Close()) }()
	peer.DB().SetMaxOpenConns(1)
	requirements.NoError(peer.SetConversationPolicyOverride(ctx, source, "policy-room", conversationpolicy.Cold),
		"the tier change commits while a definition change holds its lock")
	gate, err := s.db.BeginTx(ctx, nil)
	requirements.NoError(err)
	defer func() { _ = gate.Rollback() }()
	var gatePID int
	requirements.NoError(gate.QueryRowContext(ctx, `SELECT pg_backend_pid()`).Scan(&gatePID))
	requirements.NoError(s.lockProfileIdentityKeyTxContext(ctx, gate, "person-fact-generation", person))
	var peerPID int
	requirements.NoError(peer.DB().QueryRowContext(ctx, `SELECT pg_backend_pid()`).Scan(&peerPID))
	rebuilt := make(chan error, 1)
	go func() { rebuilt <- peer.RefreshConversationPolicyPeopleContext(ctx) }()
	waitForBlocker := func(blocker int) {
		var waiting bool
		for !waiting {
			select {
			case err := <-rebuilt:
				requirements.NoError(err)
				requirements.FailNow("the people rebuild finished without waiting for its locks")
			default:
			}
			requirements.NoError(ctx.Err())
			requirements.NoError(s.DB().QueryRowContext(ctx, `SELECT $1 = ANY(pg_blocking_pids($2))`, blocker, peerPID).Scan(&waiting))
		}
	}
	waitForBlocker(gatePID)
	requirements.NoError(gate.Rollback())
	waitForBlocker(holderPID)
	var locked int64
	requirements.NoError(s.DB().QueryRowContext(ctx, `SELECT id FROM persons WHERE id = $1 FOR UPDATE NOWAIT`, person).Scan(&locked),
		"the waiting rebuild holds no person row")

	requirements.NoError(holder.Rollback())
	requirements.NoError(<-rebuilt)
}
