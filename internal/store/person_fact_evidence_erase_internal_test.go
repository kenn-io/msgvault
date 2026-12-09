package store

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/conversationpolicy"
	"go.kenn.io/msgvault/internal/peoplesweep"
	"go.kenn.io/msgvault/internal/personfacts"
)

type evidenceInsertFixture struct {
	store     *Store
	sourceID  int64
	messageID int64
	personID  int64
	key       string
	input     personfacts.EvidenceInput
}

func newEvidenceInsertFixture(t *testing.T) evidenceInsertFixture {
	t.Helper()
	st := newRFC822IDBackfillBackendStore(t)
	source, err := st.GetOrCreateSource("slack", "race@example.test")
	require.NoError(t, err)
	participantID, err := st.EnsureParticipant("alice@example.test", "Alice", "example.test")
	require.NoError(t, err)
	person, _, err := st.CreatePersonFromParticipant(participantID)
	require.NoError(t, err)
	messageID, err := st.PersistMessage(&MessagePersistData{
		Message: &Message{
			SourceID: source.ID, SourceMessageID: "race-message", MessageType: "chat",
			SenderID: sql.NullInt64{Int64: participantID, Valid: true},
			SentAt:   sql.NullTime{Time: time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC), Valid: true},
		},
		Conversation: &ConversationPersistData{SourceConversationID: "channel", ConversationType: "channel"},
		BodyText:     sql.NullString{String: "I moved to Porto last spring", Valid: true},
	})
	require.NoError(t, err)
	ref, err := peoplesweep.EncodePersonSweepEvidenceRef(peoplesweep.EvidenceRef{
		SourceLane: peoplesweep.SourceConversationText, SourceID: source.ID,
		MessageID: messageID, SourceMessageID: "race-message", SpanStart: 0, SpanEnd: 5,
	})
	require.NoError(t, err)
	excerpt := "I moved to Porto last spring"
	digest := sha256.Sum256([]byte(excerpt))
	start, end := int64(0), int64(5)
	subject := person.ID
	when := time.Date(2026, 3, 2, 12, 0, 0, 0, time.UTC)
	input := personfacts.EvidenceInput{
		PersonID: person.ID, SubjectPersonID: &subject,
		SourceClass: personfacts.EvidenceArchive, Directness: personfacts.DirectSelf,
		Authority: personfacts.AuthorityOrdinary, SourceRef: ref,
		SpanStart: &start, SpanEnd: &end, Excerpt: excerpt,
		ContentSHA256: hex.EncodeToString(digest[:]), SourceVersion: "v1",
		EventTime: when, RecordedTime: when, IdentityScore: 1000,
	}
	key, err := personfacts.EvidenceKey(input)
	require.NoError(t, err)
	return evidenceInsertFixture{store: st, sourceID: source.ID, messageID: messageID,
		personID: person.ID, key: key, input: input}
}

func (f evidenceInsertFixture) insert(t *testing.T, tx *loggedTx) error {
	t.Helper()
	_, err := f.store.insertPersonFactEvidenceTx(t.Context(), tx, f.personID, f.key, f.input)
	return err
}

// A sweep validates its evidence before the commit transaction. If the message
// is deleted in between, the commit must not store the deleted text.
func TestPersonFactEvidenceInsertRejectsDeletedMessage(t *testing.T) {
	f := newEvidenceInsertFixture(t)
	ctx := t.Context()
	require.NoError(t, f.store.RemoveSource(f.sourceID))

	err := f.store.withTxContext(ctx, func(tx *loggedTx) error { return f.insert(t, tx) })
	require.ErrorContains(t, err, "cites deleted message")

	var rows int
	require.NoError(t, f.store.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM person_fact_evidence`).Scan(&rows))
	assert.Zero(t, rows)
}

// On SQLite a message that takes over the deleted message's row ID must not
// let the sweep store the deleted message's text.
func TestPersonFactEvidenceInsertRejectsReusedMessageID(t *testing.T) {
	f := newEvidenceInsertFixture(t)
	if f.store.IsPostgreSQL() {
		t.Skip("PostgreSQL sequences never reuse a message ID")
	}
	ctx := t.Context()
	require.NoError(t, f.store.MarkMessageDeleted(f.sourceID, "race-message"))
	plan, err := f.store.PlanGCContext(ctx, GCFilter{})
	require.NoError(t, err)
	_, err = f.store.ExecuteGCContext(ctx, plan)
	require.NoError(t, err)
	replacementID, err := f.store.PersistMessage(&MessagePersistData{
		Message:      &Message{SourceID: f.sourceID, SourceMessageID: "replacement-message", MessageType: "chat"},
		Conversation: &ConversationPersistData{SourceConversationID: "channel", ConversationType: "channel"},
		BodyText:     sql.NullString{String: "Synthetic replacement body", Valid: true},
	})
	require.NoError(t, err)
	require.Equal(t, f.messageID, replacementID, "the import reuses the deleted row ID")

	err = f.store.withTxContext(ctx, func(tx *loggedTx) error { return f.insert(t, tx) })
	require.ErrorContains(t, err, "cites deleted message")
}

// On PostgreSQL a message delete can start while a sweep commit is storing
// evidence that quotes the message. Source removal locks messages before
// persons, and dedup deletes lock several messages in no fixed order, so the
// delete must wait for the commit instead of deadlocking with it, and the
// evidence the commit stored must still lose its text.
func TestMessageDeleteWaitsForSweepCommit(t *testing.T) {
	cases := []struct {
		name   string
		dedup  bool
		remove func(t *testing.T, st *Store, sourceID int64) error
	}{
		{name: "remove source", remove: func(t *testing.T, st *Store, sourceID int64) error {
			t.Helper()
			return st.RemoveSource(sourceID)
		}},
		{name: "remove source serialized", remove: func(t *testing.T, st *Store, sourceID int64) error {
			t.Helper()
			_, _, err := st.RemoveSourceSerialized(t.Context(), sourceID)
			return err
		}},
		{name: "dedup batch", dedup: true, remove: func(t *testing.T, st *Store, _ int64) error {
			t.Helper()
			_, err := st.DeleteDedupedBatchesContext(t.Context(), []string{"sweep-race"})
			return err
		}},
		{name: "dedup all", dedup: true, remove: func(t *testing.T, st *Store, _ int64) error {
			t.Helper()
			_, _, err := st.DeleteAllDedupedContext(t.Context())
			return err
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newPersonSweepApplyFixture(t, "pg-delete-during-commit", true)
			if !f.store.IsPostgreSQL() {
				t.Skip("SQLite serializes writers, so the two transactions cannot overlap")
			}
			ctx := t.Context()
			var participantID int64
			require.NoError(t, f.store.db.QueryRowContext(ctx, f.store.Rebind(
				`SELECT participant_id FROM person_participants WHERE person_id = ? ORDER BY participant_id LIMIT 1`),
				f.personID).Scan(&participantID))
			source, err := f.store.GetOrCreateSource("slack", "sweep-remove@example.test")
			require.NoError(t, err)
			const bodyText = "synthetic brief evidence"
			persist := func(sourceMessageID string) int64 {
				id, err := f.store.PersistMessage(&MessagePersistData{
					Message: &Message{
						SourceID: source.ID, SourceMessageID: sourceMessageID, MessageType: "chat",
						SenderID: sql.NullInt64{Int64: participantID, Valid: true},
					},
					Conversation: &ConversationPersistData{SourceConversationID: "channel", ConversationType: "channel"},
					BodyText:     sql.NullString{String: bodyText, Valid: true},
				})
				require.NoError(t, err)
				return id
			}
			keptID := persist("kept-message")
			messageID := persist("remove-message")
			require.NoError(t, f.store.SetConversationPolicyOverride(ctx, source.ID, "channel", conversationpolicy.Full))
			makeRef := func(id int64, sourceMessageID string) string {
				ref, err := peoplesweep.EncodePersonSweepEvidenceRef(peoplesweep.EvidenceRef{
					SourceLane: peoplesweep.SourceConversationText, SourceID: source.ID,
					MessageID: id, SourceMessageID: sourceMessageID, SpanStart: 0, SpanEnd: 12,
				})
				require.NoError(t, err)
				return ref
			}
			sourceVersion := "message/v1:" + sweepSHA256(canonicalSweepMessageText("", bodyText, ""))
			erasedRef := makeRef(messageID, "remove-message")
			sweepRef := erasedRef
			if tc.dedup {
				// Seed historical evidence before hiding the duplicate so the
				// concurrent call exercises only dedup deletion against the
				// maintenance gate, while the paused sweep cites the live copy.
				seedBrief := briefApplyResult(f.personID, erasedRef)
				seedBrief.Evidence[0].SourceVersion = sourceVersion
				seedKey, err := personfacts.EvidenceKey(seedBrief.Evidence[0])
				require.NoError(t, err)
				require.NoError(t, f.store.withTxContext(ctx, func(tx *loggedTx) error {
					_, err := f.store.insertPersonFactEvidenceTx(ctx, tx, f.personID, seedKey, seedBrief.Evidence[0])
					return err
				}))
				_, err = f.store.MergeDuplicates(ctx, keptID, []int64{messageID}, "sweep-race")
				require.NoError(t, err)
				sweepRef = makeRef(keptID, "kept-message")
			}
			f.request.Batches = append(f.request.Batches, reserveBriefCall(t, f, strings.Repeat("1", 64)))
			f.request.Usage = addBriefUsage(f.request.Usage, peoplesweep.Usage{Requests: 1,
				InputTokens: 3, OutputTokens: 2, EstimatedCostMicroUSD: 5})
			f.request.Brief = briefApplyResult(f.personID, sweepRef)
			f.request.Brief.Evidence[0].SourceVersion = sourceVersion

			entered, release := make(chan struct{}), make(chan struct{})
			var enterOnce, releaseOnce sync.Once
			t.Cleanup(func() { releaseOnce.Do(func() { close(release) }) })
			// The projection stage runs after the person locks and before the
			// brief evidence checks its cited message.
			sweepCtx := withPersonSweepApplyFailpoint(ctx, func(stage string) error {
				if stage == "projection" {
					enterOnce.Do(func() { close(entered) })
					<-release
				}
				return nil
			})
			applyDone := make(chan error, 1)
			go func() {
				_, err := f.store.applyPersonSweepWithAligner(sweepCtx, f.request, &stubBriefAligner{})
				applyDone <- err
			}()
			select {
			case <-entered:
			case err := <-applyDone:
				require.Failf(t, "sweep commit ended before the projection stage", "error: %v", err)
			}
			removeDone := make(chan error, 1)
			go func() { removeDone <- tc.remove(t, f.store, source.ID) }()
			require.Eventually(t, func() bool {
				var waiting int
				err := f.store.db.QueryRowContext(ctx, `
					SELECT COUNT(*) FROM pg_stat_activity
					WHERE datname = current_database() AND wait_event_type = 'Lock'`).Scan(&waiting)
				return err == nil && waiting > 0
			}, 30*time.Second, 20*time.Millisecond)
			releaseOnce.Do(func() { close(release) })
			require.NoError(t, <-applyDone)
			require.NoError(t, <-removeDone)

			var excerpt string
			require.NoError(t, f.store.db.QueryRowContext(ctx, f.store.Rebind(
				`SELECT excerpt FROM person_fact_evidence WHERE source_ref = ?`), erasedRef).Scan(&excerpt))
			assert.Empty(t, excerpt, "evidence committed before the delete kept the deleted text")
		})
	}
}
