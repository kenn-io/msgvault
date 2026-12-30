package store_test

import (
	"context"
	"database/sql"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/peoplesweep"
	"go.kenn.io/msgvault/internal/personfacts"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
)

func TestRemoveSourceErasesSweptEvidenceExcerpt(t *testing.T) {
	f, worker, _ := newProjectionFreshnessSweep(t)
	ctx := t.Context()
	before, err := f.store.ListPersonFactEvidenceContext(ctx, f.alicePersonID,
		personfacts.EvidenceFilter{Limit: 50})
	require.NoError(t, err)
	require.Len(t, before, 1)
	require.Contains(t, before[0].Input.Excerpt, "I live in Lisbon")

	require.NoError(t, f.store.RemoveSource(f.sourceID))

	after, err := f.store.ListPersonFactEvidenceContext(ctx, f.alicePersonID,
		personfacts.EvidenceFilter{Limit: 50})
	require.NoError(t, err)
	require.Len(t, after, 1)
	erased := after[0]
	assert.Empty(t, erased.Input.Excerpt, "excerpt outlived its source")
	assert.Empty(t, erased.Input.SourceURL)
	assert.Equal(t, before[0].Key, erased.Key, "the ledger keeps the evidence identity")
	assert.Equal(t, before[0].Input.ContentSHA256, erased.Input.ContentSHA256)
	assert.Equal(t, before[0].Input.SourceRef, erased.Input.SourceRef)
	assert.Equal(t, before[0].Input.SpanStart, erased.Input.SpanStart)
	assert.Equal(t, before[0].Input.SpanEnd, erased.Input.SpanEnd)

	// Erasing the text must not stop the next sweep from retiring the value.
	runFreshnessSweep(t, worker, f.alicePersonID)
	healed, err := f.store.ListPersonFactEvidenceContext(ctx, f.alicePersonID,
		personfacts.EvidenceFilter{Limit: 50})
	require.NoError(t, err)
	require.Len(t, healed, 1)
	assert.False(t, healed[0].Supported)
	require.NotNil(t, healed[0].LatestStatus)
	assert.Equal(t, personfacts.EvidenceStatusSourceDeleted, healed[0].LatestStatus.Reason)
	assert.Empty(t, healed[0].Input.Excerpt)
	assert.NotContains(t, currentLocations(t, f), "Lisbon")
}

type evidenceEraseFixture struct {
	store           *store.Store
	personID        int64
	participantID   int64
	removedSourceID int64
	keptSourceID    int64
	removedConvID   int64
	removedID       int64
	keptID          int64
	removedEvidence int64
	keptEvidence    int64
}

func newEvidenceEraseFixture(t *testing.T) evidenceEraseFixture {
	t.Helper()
	return newEvidenceEraseFixtureOn(t, testutil.NewTestStore(t), "chat")
}

func newEvidenceEraseFixtureOn(t *testing.T, st *store.Store, removedType string) evidenceEraseFixture {
	t.Helper()
	removed, err := st.GetOrCreateSource("slack", "removed@example.test")
	require.NoError(t, err)
	kept, err := st.GetOrCreateSource("slack", "kept@example.test")
	require.NoError(t, err)
	participantID, err := st.EnsureParticipant("alice@example.test", "Alice", "example.test")
	require.NoError(t, err)
	person, _, err := st.CreatePersonFromParticipant(participantID)
	require.NoError(t, err)
	f := evidenceEraseFixture{
		store: st, personID: person.ID, participantID: participantID,
		removedSourceID: removed.ID, keptSourceID: kept.ID,
	}
	f.removedID = f.persist(t, removed.ID, "removed-message", removedType, "Synthetic removed body")
	f.keptID = f.persist(t, kept.ID, "kept-message", "chat", "Synthetic kept body")
	require.NoError(t, st.DB().QueryRowContext(t.Context(), st.Rebind(
		`SELECT conversation_id FROM messages WHERE id = ?`), f.removedID).Scan(&f.removedConvID))
	f.removedEvidence = f.seedEvidence(t, "removed", removed.ID, f.removedID, "I moved to Porto last spring")
	f.keptEvidence = f.seedEvidence(t, "kept", kept.ID, f.keptID, "I work at Example Labs")
	return f
}

func (f evidenceEraseFixture) persist(
	t *testing.T, sourceID int64, sourceMessageID, messageType, body string,
) int64 {
	t.Helper()
	id, err := f.store.PersistMessage(&store.MessagePersistData{
		Message: &store.Message{
			SourceID: sourceID, SourceMessageID: sourceMessageID, MessageType: messageType,
			SenderID: sql.NullInt64{Int64: f.participantID, Valid: true},
			SentAt:   sql.NullTime{Time: time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC), Valid: true},
		},
		Conversation: &store.ConversationPersistData{
			SourceConversationID: "channel", ConversationType: "channel",
		},
		BodyText: sql.NullString{String: body, Valid: true},
	})
	require.NoError(t, err)
	return id
}

// seedEvidence stores an archive evidence row the way a people sweep would,
// citing one message through the versioned person-sweep source reference.
func (f evidenceEraseFixture) seedEvidence(
	t *testing.T, key string, sourceID, messageID int64, excerpt string,
) int64 {
	t.Helper()
	ref, err := peoplesweep.EncodePersonSweepEvidenceRef(peoplesweep.EvidenceRef{
		SourceLane: peoplesweep.SourceConversationText, SourceID: sourceID,
		MessageID: messageID, SourceMessageID: key + "-message", SpanStart: 0, SpanEnd: 5,
	})
	require.NoError(t, err)
	now := time.Date(2026, 3, 2, 12, 0, 0, 0, time.UTC)
	var id int64
	require.NoError(t, f.store.DB().QueryRowContext(t.Context(), f.store.Rebind(`
		INSERT INTO person_fact_evidence
			(person_id, evidence_key, source_class, directness, authority, source_ref,
			 source_url, span_start, span_end, excerpt, content_sha256, source_version,
			 event_time, recorded_time, identity_score)
		VALUES (?, ?, 'archive', 'direct-self', 'ordinary', ?, ?, 0, 5, ?, ?, 'v1', ?, ?, 1000)
		RETURNING id`),
		f.personID, "evidence-"+key, ref, "https://chat.example.test/"+key, excerpt,
		"sha-"+key, now, now).Scan(&id))
	return id
}

func (f evidenceEraseFixture) evidenceText(t *testing.T, id int64) (string, string) {
	t.Helper()
	var excerpt, sourceURL string
	require.NoError(t, f.store.DB().QueryRowContext(t.Context(), f.store.Rebind(
		`SELECT excerpt, source_url FROM person_fact_evidence WHERE id = ?`), id).
		Scan(&excerpt, &sourceURL))
	return excerpt, sourceURL
}

func TestHardDeletePathsEraseEvidenceExcerpts(t *testing.T) {
	st := testutil.NewTestStore(t)
	cases := []struct {
		name        string
		messageType string
		sqliteOnly  bool
		remove      func(t *testing.T, f evidenceEraseFixture)
	}{
		{name: "remove source", messageType: "chat", remove: func(t *testing.T, f evidenceEraseFixture) {
			t.Helper()
			require.NoError(t, f.store.RemoveSource(f.removedSourceID))
		}},
		{name: "remove source serialized", messageType: "chat", remove: func(t *testing.T, f evidenceEraseFixture) {
			t.Helper()
			_, _, err := f.store.RemoveSourceSerialized(t.Context(), f.removedSourceID)
			require.NoError(t, err)
		}},
		{name: "gc", messageType: "chat", sqliteOnly: true, remove: func(t *testing.T, f evidenceEraseFixture) {
			t.Helper()
			require.NoError(t, f.store.MarkMessageDeleted(f.removedSourceID, "removed-message"))
			plan, err := f.store.PlanGCContext(t.Context(), store.GCFilter{})
			require.NoError(t, err)
			_, err = f.store.ExecuteGCContext(t.Context(), plan)
			require.NoError(t, err)
		}},
		{name: "channel purge", messageType: "chat", remove: func(t *testing.T, f evidenceEraseFixture) {
			t.Helper()
			require.NoError(t, f.store.PurgeChannelContext(t.Context(), f.removedSourceID, "channel"))
		}},
		{name: "dedup batch", messageType: "chat", remove: func(t *testing.T, f evidenceEraseFixture) {
			t.Helper()
			_, err := f.store.MergeDuplicates(t.Context(), f.keptID, []int64{f.removedID}, "erase-batch")
			require.NoError(t, err)
			_, err = f.store.DeleteDedupedBatchContext(t.Context(), "erase-batch")
			require.NoError(t, err)
		}},
		{name: "dedup all", messageType: "chat", remove: func(t *testing.T, f evidenceEraseFixture) {
			t.Helper()
			_, err := f.store.MergeDuplicates(t.Context(), f.keptID, []int64{f.removedID}, "erase-all")
			require.NoError(t, err)
			_, _, err = f.store.DeleteAllDedupedContext(t.Context())
			require.NoError(t, err)
		}},
		{name: "source message id migration", messageType: "chat", remove: func(t *testing.T, f evidenceEraseFixture) {
			t.Helper()
			f.persist(t, f.removedSourceID, "migrated-message", "chat", "Synthetic migrated body")
			_, err := f.store.MigrateSourceMessageID(t.Context(), f.removedSourceID,
				f.removedConvID, "removed-message", "migrated-message")
			require.NoError(t, err)
		}},
		{name: "matrix placeholder", messageType: "matrix", remove: func(t *testing.T, f evidenceEraseFixture) {
			t.Helper()
			require.NoError(t, f.store.DeleteMatrixPlaceholder(t.Context(), f.removedSourceID, f.removedID))
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			store.EmptyArchiveForTest(t, st)
			f := newEvidenceEraseFixtureOn(t, st, tc.messageType)
			if tc.sqliteOnly && f.store.IsPostgreSQL() {
				t.Skip("SQLite-only delete path")
			}
			tc.remove(t, f)

			var remaining int
			require.NoError(t, f.store.DB().QueryRowContext(t.Context(), f.store.Rebind(
				`SELECT COUNT(*) FROM messages WHERE id = ?`), f.removedID).Scan(&remaining))
			require.Zero(t, remaining, "the delete path must hard-delete the message")

			excerpt, sourceURL := f.evidenceText(t, f.removedEvidence)
			assert.Empty(t, excerpt, "excerpt outlived its message")
			assert.Empty(t, sourceURL, "source URL outlived its message")
			excerpt, sourceURL = f.evidenceText(t, f.keptEvidence)
			assert.Equal(t, "I work at Example Labs", excerpt)
			assert.Equal(t, "https://chat.example.test/kept", sourceURL)
		})
	}
}

func TestInitSchemaErasesEvidenceOfAlreadyDeletedMessages(t *testing.T) {
	f := newEvidenceEraseFixture(t)
	ctx := t.Context()
	// Simulate an archive whose account was removed before deletes erased
	// evidence text: the message is gone but its excerpt is still stored.
	_, err := f.store.DB().ExecContext(ctx, f.store.Rebind(
		`DELETE FROM messages WHERE id = ?`), f.removedID)
	require.NoError(t, err)
	_, err = f.store.DB().ExecContext(ctx,
		`DELETE FROM applied_migrations WHERE name = 'person_fact_evidence_erase_v1'`)
	require.NoError(t, err)
	excerpt, _ := f.evidenceText(t, f.removedEvidence)
	require.NotEmpty(t, excerpt)

	require.NoError(t, f.store.InitSchemaContext(ctx))

	excerpt, sourceURL := f.evidenceText(t, f.removedEvidence)
	assert.Empty(t, excerpt, "excerpt outlived its message")
	assert.Empty(t, sourceURL)
	excerpt, sourceURL = f.evidenceText(t, f.keptEvidence)
	assert.Equal(t, "I work at Example Labs", excerpt)
	assert.Equal(t, "https://chat.example.test/kept", sourceURL)
}

func TestPrepareSchemaForDaemonDefersEvidenceErasure(t *testing.T) {
	f := newEvidenceEraseFixture(t)
	ctx := t.Context()
	now := time.Date(2026, 3, 2, 12, 0, 0, 0, time.UTC)
	fp := strings.Repeat("a", 64)
	var genID, briefID int64
	require.NoError(t, f.store.DB().QueryRowContext(ctx, f.store.Rebind(`
		INSERT INTO person_fact_generations
			(person_id, generation_key, source_cursors_json, program_id, program_version,
			 program_fingerprint, catalog_fingerprint, provider, provider_version,
			 model, model_version, provider_policy_fingerprint, resolved_at)
		VALUES (?, 'erase-test-gen', '{}', 'prog', '1', ?, 'cat', 'prov', '1', 'model', '1', 'policy', ?)
		RETURNING id`), f.personID, fp, now).Scan(&genID))
	require.NoError(t, f.store.DB().QueryRowContext(ctx, f.store.Rebind(`
		INSERT INTO person_briefs
			(person_id, version, generation_id, status, program_id, program_version,
			 program_fingerprint, provider, provider_version, model, model_version,
			 provider_policy_fingerprint, boundary_json, structured_json, rendered_text,
			 renderer_policy, generated_at)
		VALUES (?, 1, ?, 'current', 'prog', '1', ?, 'prov', '1', 'model', '1', 'policy',
		        '{}', '{}', 'brief text', 'v1', ?)
		RETURNING id`), f.personID, genID, fp, now).Scan(&briefID))
	_, err := f.store.DB().ExecContext(ctx, f.store.Rebind(`
		INSERT INTO person_brief_evidence (brief_id, ordinal, evidence_id)
		VALUES (?, 0, ?), (?, 1, ?)`), briefID, f.removedEvidence, briefID, f.keptEvidence)
	require.NoError(t, err)

	_, err = f.store.DB().ExecContext(ctx, f.store.Rebind(
		`DELETE FROM messages WHERE id = ?`), f.removedID)
	require.NoError(t, err)
	_, err = f.store.DB().ExecContext(ctx,
		`DELETE FROM applied_migrations WHERE name = 'person_fact_evidence_erase_v1'`)
	require.NoError(t, err)
	_, err = f.store.DB().ExecContext(ctx, f.store.Rebind(
		`UPDATE archive_metadata SET value = ? WHERE key = 'schema_version'`),
		strconv.Itoa(store.SchemaVersion-1))
	require.NoError(t, err)

	finish, err := f.store.PrepareSchemaForDaemonContext(ctx)
	require.NoError(t, err)
	require.NotNil(t, finish)

	excerpt, sourceURL := f.evidenceText(t, f.removedEvidence)
	assert.NotEmpty(t, excerpt, "daemon startup must defer evidence erasure off the synchronous startup path")
	assert.NotEmpty(t, sourceURL)
	version, err := f.store.SchemaVersionContext(ctx)
	require.NoError(t, err)
	assert.Equal(t, store.SchemaVersion-1, version, "schema version must not be stamped before deferred evidence erasure finishes")

	// While deferred erasure is still pending, evidence and brief reads must
	// redact deleted-message excerpts and source URLs without blocking saved messages.
	assertEvidenceRedacted := func(readCtx context.Context, phase string) {
		t.Helper()
		rows, readErr := f.store.ListPersonFactEvidenceContext(readCtx, f.personID, personfacts.EvidenceFilter{Limit: 50})
		require.NoError(t, readErr)
		require.Len(t, rows, 2)
		byID := map[int64]personfacts.Evidence{}
		for _, row := range rows {
			byID[row.ID] = row
		}
		assert.Empty(t, byID[f.removedEvidence].Input.Excerpt, "%s: deleted-message excerpt must be redacted", phase)
		assert.Empty(t, byID[f.removedEvidence].Input.SourceURL, "%s: deleted-message source URL must be redacted", phase)
		assert.Equal(t, "I work at Example Labs", byID[f.keptEvidence].Input.Excerpt, "%s: live-message excerpt must remain readable", phase)
		assert.Equal(t, "https://chat.example.test/kept", byID[f.keptEvidence].Input.SourceURL, "%s: live-message source URL must remain readable", phase)

		pointers, briefErr := f.store.ListPersonBriefEvidenceContext(readCtx, briefID)
		require.NoError(t, briefErr)
		require.Len(t, pointers, 2)
		byPtrID := map[int64]store.PersonBriefEvidencePointer{}
		for _, ptr := range pointers {
			byPtrID[ptr.EvidenceID] = ptr
		}
		assert.Empty(t, byPtrID[f.removedEvidence].SourceURL, "%s: deleted-message brief source URL must be redacted", phase)
		assert.Equal(t, "https://chat.example.test/kept", byPtrID[f.keptEvidence].SourceURL, "%s: live-message brief source URL must remain readable", phase)
	}
	assertEvidenceRedacted(ctx, "pending")

	// Open and pin a read snapshot before background cleanup completes, then
	// complete cleanup while that snapshot stays open. Reads inside the pinned
	// pre-cleanup snapshot must still redact deleted-message excerpts and URLs.
	spanningCtx, releaseSpanning, err := f.store.BeginReadSnapshotContext(ctx)
	require.NoError(t, err)
	defer releaseSpanning()
	var pinnedID int64
	require.NoError(t, store.ReadDBContext(spanningCtx, f.store.DB()).QueryRowContext(spanningCtx,
		`SELECT id FROM person_fact_evidence LIMIT 1`).Scan(&pinnedID))

	require.NoError(t, finish(ctx))

	assertEvidenceRedacted(spanningCtx, "spanning-cleanup-completion")
	releaseSpanning()

	assertEvidenceRedacted(ctx, "after-cleanup")
	excerpt, sourceURL = f.evidenceText(t, f.removedEvidence)
	assert.Empty(t, excerpt, "deferred upgrade finish must erase deleted-message evidence excerpt")
	assert.Empty(t, sourceURL)
	excerpt, sourceURL = f.evidenceText(t, f.keptEvidence)
	assert.Equal(t, "I work at Example Labs", excerpt)
	assert.Equal(t, "https://chat.example.test/kept", sourceURL)
	version, err = f.store.SchemaVersionContext(ctx)
	require.NoError(t, err)
	assert.Equal(t, store.SchemaVersion, version)
}

func TestEvidenceErasureFollowsSourceMerge(t *testing.T) {
	cases := []struct {
		name       string
		sqliteOnly bool
		remove     func(t *testing.T, f evidenceEraseFixture, sourceMessageID string)
	}{
		{name: "gc", sqliteOnly: true, remove: func(t *testing.T, f evidenceEraseFixture, sourceMessageID string) {
			t.Helper()
			require.NoError(t, f.store.MarkMessageDeleted(f.keptSourceID, sourceMessageID))
			plan, err := f.store.PlanGCContext(t.Context(), store.GCFilter{})
			require.NoError(t, err)
			_, err = f.store.ExecuteGCContext(t.Context(), plan)
			require.NoError(t, err)
		}},
		{name: "dedup batch", remove: func(t *testing.T, f evidenceEraseFixture, _ string) {
			t.Helper()
			survivorID := f.persist(t, f.keptSourceID, "survivor-message", "chat", "Synthetic removed body")
			_, err := f.store.MergeDuplicates(t.Context(), survivorID, []int64{f.removedID}, "merged-batch")
			require.NoError(t, err)
			_, err = f.store.DeleteDedupedBatchContext(t.Context(), "merged-batch")
			require.NoError(t, err)
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newEvidenceEraseFixture(t)
			if tc.sqliteOnly && f.store.IsPostgreSQL() {
				t.Skip("SQLite-only delete path")
			}
			ctx := t.Context()
			// The evidence was recorded before the merge, so it cites the
			// message's original source and provider ID.
			_, err := f.store.MergeSourcesContext(ctx, store.MergeSourcesRequest{
				FromSourceID: f.removedSourceID, IntoSourceID: f.keptSourceID})
			require.NoError(t, err)
			var sourceID int64
			var sourceMessageID string
			require.NoError(t, f.store.DB().QueryRowContext(ctx, f.store.Rebind(
				`SELECT source_id, source_message_id FROM messages WHERE id = ?`), f.removedID).
				Scan(&sourceID, &sourceMessageID))
			require.Equal(t, f.keptSourceID, sourceID, "the merge moves the message")

			// An unrelated hard delete must not erase a merged message's quote.
			_, _, err = f.store.DeleteAllDedupedContext(ctx)
			require.NoError(t, err)
			excerpt, _ := f.evidenceText(t, f.removedEvidence)
			require.Equal(t, "I moved to Porto last spring", excerpt)

			tc.remove(t, f, sourceMessageID)

			excerpt, sourceURL := f.evidenceText(t, f.removedEvidence)
			assert.Empty(t, excerpt, "excerpt outlived its merged message")
			assert.Empty(t, sourceURL)
			excerpt, _ = f.evidenceText(t, f.keptEvidence)
			assert.Equal(t, "I work at Example Labs", excerpt)
		})
	}
}

func TestInitSchemaErasesEvidenceWhenMessageIDIsReused(t *testing.T) {
	f := newEvidenceEraseFixture(t)
	if f.store.IsPostgreSQL() {
		t.Skip("PostgreSQL sequences never reuse a message ID")
	}
	ctx := t.Context()
	lastID := f.persist(t, f.removedSourceID, "last-message", "chat", "Synthetic last body")
	lastEvidence := f.seedEvidence(t, "last", f.removedSourceID, lastID, "My new number ends in 42")
	// An older release deleted the newest message without erasing its quote,
	// and the next import in the same source took over its row ID.
	_, err := f.store.DB().ExecContext(ctx, `DELETE FROM messages WHERE id = ?`, lastID)
	require.NoError(t, err)
	require.Equal(t, lastID, f.persist(t, f.removedSourceID, "replacement-message", "chat", "Synthetic replacement body"))
	_, err = f.store.DB().ExecContext(ctx,
		`DELETE FROM applied_migrations WHERE name = 'person_fact_evidence_erase_v1'`)
	require.NoError(t, err)

	require.NoError(t, f.store.InitSchemaContext(ctx))

	excerpt, _ := f.evidenceText(t, lastEvidence)
	assert.Empty(t, excerpt, "excerpt survived because another message took its row ID")
	excerpt, _ = f.evidenceText(t, f.removedEvidence)
	assert.Equal(t, "I moved to Porto last spring", excerpt, "evidence for a live message stays")
}
