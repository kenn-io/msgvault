package cmd

import (
	"database/sql"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	_ "github.com/duckdb/duckdb-go/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/conversationpolicy"
	"go.kenn.io/msgvault/internal/query"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
)

func TestBuildCache_SlackDefaultIdentityResolvesOwnerParticipant(t *testing.T) {
	require := require.New(t)
	tmp := t.TempDir()
	dbPath := filepath.Join(tmp, "msgvault.db")
	analyticsDir := filepath.Join(tmp, "analytics")

	st := testutil.NewSQLiteTestStoreAt(t, dbPath)

	src, err := st.GetOrCreateSource("slack", "T01:UME")
	require.NoError(err)
	confirmDefaultSlackIdentity(t.Context(), io.Discard, st, src.ID, "T01", "UME", testDiscardLogger())
	ownerID, err := st.EnsureParticipantByIdentifier("slack", "T01:UME", "Me")
	require.NoError(err)
	convID, err := st.EnsureConversationWithType(src.ID, "D01", "direct_chat", "Alice")
	require.NoError(err)
	messageID, err := st.UpsertMessage(&store.Message{
		ConversationID:  convID,
		SourceID:        src.ID,
		SourceMessageID: "D01:123.000100",
		MessageType:     "slack",
		SenderID:        sql.NullInt64{Int64: ownerID, Valid: true},
		SentAt:          sql.NullTime{Time: time.Date(2026, 7, 29, 12, 0, 0, 0, time.UTC), Valid: true},
		ReceivedAt:      sql.NullTime{Time: time.Date(2026, 7, 29, 12, 0, 0, 0, time.UTC), Valid: true},
	})
	require.NoError(err)
	require.NoError(st.ReplaceMessageRecipients(messageID, "from", []int64{ownerID}, []string{"Me"}))
	require.NoError(st.Close())

	result, err := buildCache(t.Context(), dbPath, analyticsDir, false)
	require.NoError(err)
	require.False(result.Skipped)

	duckdb, err := sql.Open("duckdb", "")
	require.NoError(err)
	defer func() { _ = duckdb.Close() }()

	ownerPattern := filepath.Join(analyticsDir, "owner_participants", "*.parquet")
	var ownerRows int
	require.NoError(duckdb.QueryRowContext(
		t.Context(),
		`SELECT COUNT(*) FROM read_parquet(?) WHERE source_id = ? AND participant_id = ?`,
		ownerPattern, src.ID, ownerID,
	).Scan(&ownerRows))
	assert.Equal(t, 1, ownerRows, "the default Slack identity must resolve to its namespaced participant")

	messagePattern := filepath.Join(analyticsDir, "messages", "**", "*.parquet")
	var isFromMe bool
	require.NoError(duckdb.QueryRowContext(
		t.Context(),
		`SELECT is_from_me FROM read_parquet(?, hive_partitioning=true) WHERE id = ?`,
		messagePattern, messageID,
	).Scan(&isFromMe))
	assert.True(t, isFromMe, "owner resolution must feed Slack relationship analytics")
}

func TestBuildCache_FromRecipientChangeRefreshesOwner(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	dbPath := filepath.Join(t.TempDir(), "msgvault.db")
	analyticsDir := filepath.Join(t.TempDir(), "analytics")
	st := testutil.NewSQLiteTestStoreAt(t, dbPath)
	src, err := st.GetOrCreateSource("slack", "synthetic-owner")
	require.NoError(err)
	conv, err := st.EnsureConversationWithType(src.ID, "thread", "direct_chat", "Synthetic")
	require.NoError(err)
	require.NoError(st.SetConversationPolicyOverride(t.Context(), src.ID, "thread", conversationpolicy.Full))
	first, err := st.EnsureParticipant("first@example.test", "First", "example.test")
	require.NoError(err)
	second, err := st.EnsureParticipant("second@example.test", "Second", "example.test")
	require.NoError(err)
	id, err := st.UpsertMessage(&store.Message{
		ConversationID: conv, SourceID: src.ID, SourceMessageID: "message", MessageType: "slack",
		IsFromMe: true, SentAt: sql.NullTime{Time: time.Date(2025, 1, 1, 12, 0, 0, 0, time.UTC), Valid: true},
	})
	require.NoError(err)
	require.NoError(st.ReplaceMessageRecipients(id, "from", []int64{first}, []string{"First"}))
	_, err = buildCacheAuto(t.Context(), dbPath, analyticsDir)
	require.NoError(err)
	require.NoError(st.ReplaceMessageRecipients(id, "from", []int64{second}, []string{"Second"}))
	var isFromMe bool
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT is_from_me FROM messages WHERE id = ?`, id).Scan(&isFromMe))
	require.True(isFromMe)
	assert.True(cacheNeedsBuild(dbPath, analyticsDir).FullRebuild)
	_, err = buildCacheAuto(t.Context(), dbPath, analyticsDir)
	require.NoError(err)
	db, err := sql.Open("duckdb", "")
	require.NoError(err)
	t.Cleanup(func() { _ = db.Close() })
	var owner int64
	require.NoError(db.QueryRowContext(t.Context(), `SELECT owner_participant_id FROM read_parquet(?, hive_partitioning=true) WHERE id = ?`,
		filepath.Join(analyticsDir, "messages", "**", "*.parquet"), id).Scan(&owner))
	assert.Equal(second, owner)
	var isSender, isOwner bool
	require.NoError(db.QueryRowContext(t.Context(), `SELECT is_sender, is_owner FROM read_parquet(?, hive_partitioning=true)
		WHERE message_id = ? AND canonical_id = ?`,
		filepath.Join(analyticsDir, "relationship_activity", "**", "*.parquet"), id, second).Scan(&isSender, &isOwner))
	assert.True(isSender)
	assert.True(isOwner)
}

// TestBuildCache_DerivesIsFromMeAndIdentityDatasets verifies that:
//   - messages Parquet gains a derived is_from_me column: true when the
//     sender's participant email case-insensitively matches a confirmed
//     account_identities address for the message's source, even when the
//     stored is_from_me is false.
//   - owner_participants maps a source to every participant that resolves
//     to one of its confirmed identities.
//   - participant_clusters maps linked participants to their smaller-ID
//     canonical member after a rebuild.
func TestBuildCache_DerivesIsFromMeAndIdentityDatasets(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	tmp := t.TempDir()
	dbPath := filepath.Join(tmp, "msgvault.db")
	analyticsDir := filepath.Join(tmp, "analytics")

	st := testutil.NewSQLiteTestStoreAt(t, dbPath)

	src, err := st.GetOrCreateSource("gmail", "owner@example.com")
	require.NoError(err)
	require.NoError(st.AddAccountIdentity(src.ID, "owner@example.com", "manual"))

	convID, err := st.EnsureConversation(t.Context(), src.ID, "thread-1", "Hi")
	require.NoError(err)

	// The owner's participant email differs only in case from the confirmed
	// identity address, exercising the case-insensitive match.
	ownerParticipantID, err := st.EnsureParticipant("Owner@Example.com", "Owner", "example.com")
	require.NoError(err)
	otherParticipantID, err := st.EnsureParticipant("other@example.com", "Other", "example.com")
	require.NoError(err)

	ownerMsgID, err := st.UpsertMessage(&store.Message{
		ConversationID:  convID,
		SourceID:        src.ID,
		SourceMessageID: "m1",
		MessageType:     "email",
		SentAt:          sql.NullTime{Time: time.Date(2024, 5, 1, 12, 0, 0, 0, time.UTC), Valid: true},
		SenderID:        sql.NullInt64{Int64: ownerParticipantID, Valid: true},
		Subject:         sql.NullString{String: "From owner", Valid: true},
		// IsFromMe left false: the export must derive true from the
		// confirmed identity match, not the stored column alone.
	})
	require.NoError(err)
	require.NoError(st.ReplaceMessageRecipients(ownerMsgID, "from", []int64{ownerParticipantID}, []string{""}))

	controlMsgID, err := st.UpsertMessage(&store.Message{
		ConversationID:  convID,
		SourceID:        src.ID,
		SourceMessageID: "m2",
		MessageType:     "email",
		SentAt:          sql.NullTime{Time: time.Date(2024, 5, 1, 13, 0, 0, 0, time.UTC), Valid: true},
		SenderID:        sql.NullInt64{Int64: otherParticipantID, Valid: true},
		Subject:         sql.NullString{String: "From other", Valid: true},
	})
	require.NoError(err)
	require.NoError(st.ReplaceMessageRecipients(controlMsgID, "from", []int64{otherParticipantID}, []string{""}))
	_, err = st.DB().ExecContext(t.Context(), st.Rebind(`
		UPDATE messages
		SET is_from_me = TRUE,
		    source_is_from_me = FALSE,
		    identity_is_from_me = TRUE
		WHERE id = ?
	`), controlMsgID)
	require.NoError(err, "simulate stale persisted effective attribution")

	require.NoError(st.Close())

	result, err := buildCache(t.Context(), dbPath, analyticsDir, false)
	require.NoError(err, "buildCache")
	require.False(result.Skipped, "buildCache unexpectedly skipped")

	duckdb, err := sql.Open("duckdb", "")
	require.NoError(err)
	defer func() { _ = duckdb.Close() }()

	msgPattern := filepath.Join(analyticsDir, "messages", "**", "*.parquet")
	var ownerIsFromMe, controlIsFromMe bool
	require.NoError(duckdb.QueryRowContext(
		t.Context(),
		`SELECT is_from_me FROM read_parquet(?, hive_partitioning=true) WHERE id = ?`,
		msgPattern, ownerMsgID).Scan(&ownerIsFromMe))
	require.NoError(duckdb.QueryRowContext(
		t.Context(),
		`SELECT is_from_me FROM read_parquet(?, hive_partitioning=true) WHERE id = ?`,
		msgPattern, controlMsgID).Scan(&controlIsFromMe))
	assert.True(ownerIsFromMe, "owner-sent message should derive is_from_me = true")
	assert.False(controlIsFromMe, "control message should not derive is_from_me")

	ownerParticipantsPattern := filepath.Join(analyticsDir, "owner_participants", "*.parquet")
	var ownerRows int
	require.NoError(duckdb.QueryRowContext(
		t.Context(),
		`SELECT COUNT(*) FROM read_parquet(?) WHERE source_id = ? AND participant_id = ?`,
		ownerParticipantsPattern, src.ID, ownerParticipantID,
	).Scan(&ownerRows))
	assert.Equal(1, ownerRows, "owner_participants should map the source to the owner participant")

	var otherRows int
	require.NoError(duckdb.QueryRowContext(
		t.Context(),
		`SELECT COUNT(*) FROM read_parquet(?) WHERE participant_id = ?`,
		ownerParticipantsPattern, otherParticipantID,
	).Scan(&otherRows))
	assert.Equal(0, otherRows, "non-owner participant should not appear in owner_participants")

	clustersPattern := filepath.Join(analyticsDir, "participant_clusters", "*.parquet")
	var initialClusterRows int
	require.NoError(duckdb.QueryRowContext(
		t.Context(),
		`SELECT COUNT(*) FROM read_parquet(?)`, clustersPattern,
	).Scan(&initialClusterRows))
	assert.Equal(0, initialClusterRows, "no participants are linked yet")

	// Link the owner and control participants (Task 1 API), then rebuild:
	// participant_clusters should map both to the smaller ID.
	st2, err := store.Open(dbPath)
	require.NoError(err, "reopen store")
	_, err = st2.LinkParticipants(ownerParticipantID, otherParticipantID)
	require.NoError(err, "LinkParticipants")
	require.NoError(st2.Close())

	result, err = buildCache(t.Context(), dbPath, analyticsDir, true)
	require.NoError(err, "buildCache full rebuild")
	require.False(result.Skipped)

	canonical := min(ownerParticipantID, otherParticipantID)
	rows, err := duckdb.QueryContext(
		t.Context(),
		`SELECT participant_id, canonical_id FROM read_parquet(?) ORDER BY participant_id`, clustersPattern)
	require.NoError(err)
	defer func() { _ = rows.Close() }()

	type clusterRow struct{ participantID, canonicalID int64 }
	var got []clusterRow
	for rows.Next() {
		var r clusterRow
		require.NoError(rows.Scan(&r.participantID, &r.canonicalID))
		got = append(got, r)
	}
	require.NoError(rows.Err())
	require.Len(got, 2, "both linked participants should appear in participant_clusters")
	for _, r := range got {
		assert.Equal(canonical, r.canonicalID, "participant %d should map to the canonical (smallest) ID", r.participantID)
	}
}

// TestBuildCache_OwnerParticipantsMatchesNonEmailIdentifiersVerbatim covers
// owners known only by a non-email identifier (e.g. an iMessage/SMS "me"
// confirmed as a phone number): owner_participants and the is_from_me
// derivation must match participant_identifiers of ANY type, not just
// 'email'. Per the identity CLI contract, email comparisons fold case but
// every other identifier type (phone, chat handle, ...) matches verbatim, so
// a case-differing non-email identifier must NOT match.
func TestBuildCache_OwnerParticipantsMatchesNonEmailIdentifiersVerbatim(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	tmp := t.TempDir()
	dbPath := filepath.Join(tmp, "msgvault.db")
	analyticsDir := filepath.Join(tmp, "analytics")

	st := testutil.NewSQLiteTestStoreAt(t, dbPath)

	src, err := st.GetOrCreateSource("imessage", "+15550100001")
	require.NoError(err)
	require.NoError(st.AddAccountIdentity(src.ID, "+15550100001", "manual"), "confirm phone identity")
	require.NoError(st.AddAccountIdentity(src.ID, "@user:matrix.org", "manual"), "confirm chat-handle identity")

	convID, err := st.EnsureConversation(t.Context(), src.ID, "thread-1", "Hi")
	require.NoError(err)

	// Owner known only by a phone participant_identifiers row, no email.
	// EnsureParticipantByPhone writes the participant_identifiers row itself.
	phoneOwnerID, err := st.EnsureParticipantByPhone(t.Context(), "+15550100001", "Phone Owner", "phone")
	require.NoError(err)

	// Case-differing non-email identifier: must NOT match verbatim.
	caseVariantID, err := st.EnsureParticipantByIdentifier("matrix", "@User:matrix.org", "Case Variant")
	require.NoError(err)

	phoneMsgID, err := st.UpsertMessage(&store.Message{
		ConversationID:  convID,
		SourceID:        src.ID,
		SourceMessageID: "m1",
		MessageType:     "sms",
		SentAt:          sql.NullTime{Time: time.Date(2024, 5, 1, 12, 0, 0, 0, time.UTC), Valid: true},
		SenderID:        sql.NullInt64{Int64: phoneOwnerID, Valid: true},
		// IsFromMe left false: the export must derive true from the
		// confirmed phone identity match.
	})
	require.NoError(err)
	require.NoError(st.ReplaceMessageRecipients(phoneMsgID, "from", []int64{phoneOwnerID}, []string{""}))

	caseVariantMsgID, err := st.UpsertMessage(&store.Message{
		ConversationID:  convID,
		SourceID:        src.ID,
		SourceMessageID: "m2",
		MessageType:     "sms",
		SentAt:          sql.NullTime{Time: time.Date(2024, 5, 1, 13, 0, 0, 0, time.UTC), Valid: true},
		SenderID:        sql.NullInt64{Int64: caseVariantID, Valid: true},
	})
	require.NoError(err)
	require.NoError(st.ReplaceMessageRecipients(caseVariantMsgID, "from", []int64{caseVariantID}, []string{""}))

	require.NoError(st.Close())

	result, err := buildCache(t.Context(), dbPath, analyticsDir, false)
	require.NoError(err, "buildCache")
	require.False(result.Skipped, "buildCache unexpectedly skipped")

	duckdb, err := sql.Open("duckdb", "")
	require.NoError(err)
	defer func() { _ = duckdb.Close() }()

	msgPattern := filepath.Join(analyticsDir, "messages", "**", "*.parquet")
	var phoneIsFromMe, caseVariantIsFromMe bool
	require.NoError(duckdb.QueryRowContext(
		t.Context(),
		`SELECT is_from_me FROM read_parquet(?, hive_partitioning=true) WHERE id = ?`,
		msgPattern, phoneMsgID).Scan(&phoneIsFromMe))
	require.NoError(duckdb.QueryRowContext(
		t.Context(),
		`SELECT is_from_me FROM read_parquet(?, hive_partitioning=true) WHERE id = ?`,
		msgPattern, caseVariantMsgID).Scan(&caseVariantIsFromMe))
	assert.True(phoneIsFromMe, "phone-identified owner message should derive is_from_me = true")
	assert.False(caseVariantIsFromMe, "a case-differing non-email identifier must not match verbatim")

	ownerParticipantsPattern := filepath.Join(analyticsDir, "owner_participants", "*.parquet")
	var phoneOwnerRows int
	require.NoError(duckdb.QueryRowContext(
		t.Context(),
		`SELECT COUNT(*) FROM read_parquet(?) WHERE source_id = ? AND participant_id = ?`,
		ownerParticipantsPattern, src.ID, phoneOwnerID,
	).Scan(&phoneOwnerRows))
	assert.Equal(1, phoneOwnerRows, "owner_participants should map the source to the phone-identified owner")

	var caseVariantRows int
	require.NoError(duckdb.QueryRowContext(
		t.Context(),
		`SELECT COUNT(*) FROM read_parquet(?) WHERE participant_id = ?`,
		ownerParticipantsPattern, caseVariantID,
	).Scan(&caseVariantRows))
	assert.Equal(0, caseVariantRows, "case-differing non-email identifier must not appear in owner_participants")
}

// TestBuildCache_AccountIdentityDriftForcesFullRebuildAndRederivesIsFromMe
// covers Finding 1 of the relationships-backend review end-to-end: after a
// build has already baked is_from_me=false for a pre-existing message,
// confirming an account identity for that message's sender must force a
// full rebuild (never the lightweight identity-only refresh, even though
// the same mutation also bumps identity_revision), and the rebuilt message
// shard must re-derive is_from_me=true.
func TestBuildCache_AccountIdentityDriftForcesFullRebuildAndRederivesIsFromMe(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	tmp := t.TempDir()
	dbPath := filepath.Join(tmp, "msgvault.db")
	analyticsDir := filepath.Join(tmp, "analytics")

	st := testutil.NewSQLiteTestStoreAt(t, dbPath)

	src, err := st.GetOrCreateSource("gmail", "owner@example.com")
	require.NoError(err)
	convID, err := st.EnsureConversation(t.Context(), src.ID, "thread-1", "Hi")
	require.NoError(err)
	owner, err := st.EnsureParticipant("owner@example.com", "Owner", "example.com")
	require.NoError(err)

	msgID, err := st.UpsertMessage(&store.Message{
		ConversationID:  convID,
		SourceID:        src.ID,
		SourceMessageID: "m1",
		MessageType:     "email",
		SentAt:          sql.NullTime{Time: time.Date(2024, 5, 1, 12, 0, 0, 0, time.UTC), Valid: true},
		SenderID:        sql.NullInt64{Int64: owner, Valid: true},
		// IsFromMe left false, and no account identity is confirmed yet, so
		// the initial build must not derive it true.
	})
	require.NoError(err)
	require.NoError(st.ReplaceMessageRecipients(msgID, "from", []int64{owner}, []string{""}))
	require.NoError(st.Close())

	result, err := buildCache(t.Context(), dbPath, analyticsDir, true)
	require.NoError(err, "initial buildCache")
	require.False(result.Skipped, "initial build must run")

	duckdb, err := sql.Open("duckdb", "")
	require.NoError(err)
	defer func() { _ = duckdb.Close() }()
	msgPattern := filepath.Join(analyticsDir, "messages", "**", "*.parquet")
	var isFromMe bool
	require.NoError(duckdb.QueryRowContext(
		t.Context(),
		`SELECT is_from_me FROM read_parquet(?, hive_partitioning=true) WHERE id = ?`,
		msgPattern, msgID).Scan(&isFromMe))
	assert.False(isFromMe, "is_from_me must be false before the identity is confirmed")

	st2, err := store.Open(dbPath)
	require.NoError(err, "reopen store")
	require.NoError(st2.AddAccountIdentity(src.ID, "owner@example.com", "manual"), "AddAccountIdentity")
	require.NoError(st2.Close())

	staleness := cacheNeedsBuild(dbPath, analyticsDir)
	assert.True(staleness.NeedsBuild, "account identity confirmation should request a build")
	assert.True(staleness.HasAccountIdentityDrift, "account identity drift signal should be set")
	assert.True(staleness.FullRebuild, "account identity drift must force a full rebuild")
	assert.False(derivedDriftOnly(staleness),
		"account identity drift must not take the identity-only refresh path")

	result, err = buildCacheAuto(t.Context(), dbPath, analyticsDir)
	require.NoError(err, "buildCacheAuto after account identity confirmation")
	require.False(result.Skipped, "account identity drift must still trigger a build")
	assert.False(result.IdentityOnly,
		"account identity drift must rewrite message shards, not take the identity-only path")

	require.NoError(duckdb.QueryRowContext(
		t.Context(),
		`SELECT is_from_me FROM read_parquet(?, hive_partitioning=true) WHERE id = ?`,
		msgPattern, msgID).Scan(&isFromMe))
	assert.True(isFromMe,
		"is_from_me must be re-derived true after the identity is confirmed and a full rebuild runs")
}

// TestBuildCache_IdentityDriftOnlyRefreshesWithoutMessageRebuild verifies
// that when identity drift (a participant link) is the only staleness
// signal, the auto-build path calls cacheops.RefreshIdentityDatasets
// instead of rewriting message shards: the message Parquet file is left
// byte-for-byte untouched (same mtime) while participant_clusters and the
// stamped identity revision are refreshed.
func TestBuildCache_IdentityDriftOnlyRefreshesWithoutMessageRebuild(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	tmp := t.TempDir()
	dbPath := filepath.Join(tmp, "msgvault.db")
	analyticsDir := filepath.Join(tmp, "analytics")

	st := testutil.NewSQLiteTestStoreAt(t, dbPath)

	src, err := st.GetOrCreateSource("gmail", "owner@example.com")
	require.NoError(err)
	convID, err := st.EnsureConversation(t.Context(), src.ID, "thread-1", "Hi")
	require.NoError(err)
	a, err := st.EnsureParticipant("alice@example.com", "Alice", "example.com")
	require.NoError(err)
	b, err := st.EnsureParticipant("alice@personal.example", "Alice P", "personal.example")
	require.NoError(err)
	msgID, err := st.UpsertMessage(&store.Message{
		ConversationID:  convID,
		SourceID:        src.ID,
		SourceMessageID: "m1",
		MessageType:     "email",
		SentAt:          sql.NullTime{Time: time.Date(2024, 5, 1, 12, 0, 0, 0, time.UTC), Valid: true},
		SenderID:        sql.NullInt64{Int64: a, Valid: true},
	})
	require.NoError(err)
	require.NoError(st.ReplaceMessageRecipients(msgID, "from", []int64{a}, []string{""}))
	require.NoError(st.Close())

	result, err := buildCache(t.Context(), dbPath, analyticsDir, false)
	require.NoError(err, "initial buildCache")
	require.False(result.Skipped, "initial build must run")

	messageShards, err := filepath.Glob(filepath.Join(analyticsDir, "messages", "*", "*.parquet"))
	require.NoError(err)
	require.NotEmpty(messageShards, "expected message shards after initial build")
	before, err := os.Stat(messageShards[0])
	require.NoError(err)

	st2, err := store.Open(dbPath)
	require.NoError(err, "reopen store")
	wantRevision, err := st2.LinkParticipants(a, b)
	require.NoError(err, "LinkParticipants")
	require.NoError(st2.Close())

	result, err = buildCacheAuto(t.Context(), dbPath, analyticsDir)
	require.NoError(err, "buildCacheAuto after identity drift")
	require.False(result.Skipped, "identity drift alone must still trigger a build")
	assert.True(result.IdentityOnly, "identity drift alone should take the lightweight refresh path")

	after, err := os.Stat(messageShards[0])
	require.NoError(err)
	assert.Equal(before.ModTime(), after.ModTime(), "message shard must be untouched by an identity-only refresh")
	assert.Equal(before.Size(), after.Size(), "message shard must be untouched by an identity-only refresh")

	state, err := query.ReadCacheSyncState(analyticsDir)
	require.NoError(err, "ReadCacheSyncState")
	assert.Equal(wantRevision, state.IdentityRevision, "_last_sync.json identity_revision")

	clustersPattern := filepath.Join(analyticsDir, "participant_clusters", "*.parquet")
	duckdb, err := sql.Open("duckdb", "")
	require.NoError(err)
	defer func() { _ = duckdb.Close() }()
	var canonicalA, canonicalB int64
	require.NoError(duckdb.QueryRowContext(
		t.Context(),
		`SELECT canonical_id FROM read_parquet(?) WHERE participant_id = ?`, clustersPattern, a,
	).Scan(&canonicalA))
	require.NoError(duckdb.QueryRowContext(
		t.Context(),
		`SELECT canonical_id FROM read_parquet(?) WHERE participant_id = ?`, clustersPattern, b,
	).Scan(&canonicalB))
	want := min(a, b)
	assert.Equal(want, canonicalA, "participant a canonical id")
	assert.Equal(want, canonicalB, "participant b canonical id")
}

// TestBuildCache_OwnerParticipantsHonorPrimaryEmailGuard covers the
// conflicting-primary-email case: a correspondent whose participant carries a
// confirmed identity address as an email identifier but has a primary email
// of their own is NOT globally the owner. An inbound primary-email envelope on
// that participant therefore stays a counterpart, while an outbound owner-
// alias envelope on the same merged participant must use the message-relative
// is_from_me attribution to treat its sender as the owner. An email-less
// participant with the same identifier still resolves as a global owner.
func TestBuildCache_OwnerParticipantsHonorPrimaryEmailGuard(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	tmp := t.TempDir()
	dbPath := filepath.Join(tmp, "msgvault.db")
	analyticsDir := filepath.Join(tmp, "analytics")

	st := testutil.NewSQLiteTestStoreAt(t, dbPath)

	src, err := st.GetOrCreateSource("gmail", "owner@example.com")
	require.NoError(err)
	require.NoError(st.AddAccountIdentity(src.ID, "owner@example.com", "manual"))

	convID, err := st.EnsureConversation(t.Context(), src.ID, "thread-1", "Hi")
	require.NoError(err)

	contactID, err := st.EnsureParticipant("contact@example.com", "Contact", "example.com")
	require.NoError(err)
	require.NoError(st.SetParticipantIdentifier(contactID, "email", "owner@example.com"))

	var aliasOnlyID int64
	require.NoError(st.DB().QueryRowContext(t.Context(), `
		INSERT INTO participants (display_name, created_at, updated_at)
		VALUES ('Alias Only', CURRENT_TIMESTAMP, CURRENT_TIMESTAMP)
		RETURNING id
	`).Scan(&aliasOnlyID), "create email-less alias participant")
	require.NoError(st.SetParticipantIdentifier(aliasOnlyID, "email", "owner@example.com"))

	inboundMsgID, err := st.UpsertMessage(&store.Message{
		ConversationID:  convID,
		SourceID:        src.ID,
		SourceMessageID: "from-contact",
		MessageType:     "email",
		SentAt:          sql.NullTime{Time: time.Date(2024, 5, 1, 12, 0, 0, 0, time.UTC), Valid: true},
		SenderID:        sql.NullInt64{Int64: contactID, Valid: true},
		Subject:         sql.NullString{String: "From contact", Valid: true},
	})
	require.NoError(err)
	require.NoError(st.ReplaceMessageRecipients(
		inboundMsgID, "from", []int64{contactID}, []string{"Contact"}))
	require.NoError(st.ReplaceMessageRecipients(
		inboundMsgID, "to", []int64{aliasOnlyID}, []string{"Alias Only"}))

	coauthorID, err := st.EnsureParticipant(
		"coauthor@example.org", "Co-author", "example.org")
	require.NoError(err)
	counterpartID, err := st.EnsureParticipant(
		"counterpart@example.net", "Counterpart", "example.net")
	require.NoError(err)
	outboundMsgID, err := st.UpsertMessage(&store.Message{
		ConversationID:  convID,
		SourceID:        src.ID,
		SourceMessageID: "from-owner-alias",
		MessageType:     "email",
		SentAt:          sql.NullTime{Time: time.Date(2024, 5, 2, 12, 0, 0, 0, time.UTC), Valid: true},
		SenderID:        sql.NullInt64{Int64: contactID, Valid: true},
		Subject:         sql.NullString{String: "From owner alias", Valid: true},
	})
	require.NoError(err)
	require.NoError(st.ReplaceMessageRecipients(
		outboundMsgID, "from", []int64{contactID, coauthorID}, []string{"Owner Alias", "Co-author"}))
	require.NoError(st.ReplaceMessageRecipients(
		outboundMsgID, "to", []int64{counterpartID}, []string{"Counterpart"}))
	_, err = st.DB().ExecContext(t.Context(), st.Rebind(`
		UPDATE message_recipients
		SET email_address = ?
		WHERE message_id = ? AND recipient_type = 'from' AND participant_id = ?
	`), "owner@example.com", outboundMsgID, contactID)
	require.NoError(err, "preserve the outbound owner-alias envelope after the participant merge")

	envelopeOutboundMsgID, err := st.UpsertMessage(&store.Message{
		ConversationID:  convID,
		SourceID:        src.ID,
		SourceMessageID: "from-owner-envelope",
		MessageType:     "email",
		SentAt:          sql.NullTime{Time: time.Date(2024, 5, 3, 12, 0, 0, 0, time.UTC), Valid: true},
		Subject:         sql.NullString{String: "From matched owner envelope", Valid: true},
	})
	require.NoError(err)
	require.NoError(st.ReplaceMessageRecipients(
		envelopeOutboundMsgID, "from",
		[]int64{contactID, coauthorID}, []string{"Owner Alias", "Co-author"}))
	require.NoError(st.ReplaceMessageRecipients(
		envelopeOutboundMsgID, "to", []int64{counterpartID}, []string{"Counterpart"}))
	_, err = st.DB().ExecContext(t.Context(), st.Rebind(`
		UPDATE message_recipients
		SET email_address = ?
		WHERE message_id = ? AND recipient_type = 'from' AND participant_id = ?
	`), "owner@example.com", envelopeOutboundMsgID, contactID)
	require.NoError(err, "record the matching owner envelope without a resolved sender")

	externalFirstMsgID, err := st.UpsertMessage(&store.Message{
		ConversationID:  convID,
		SourceID:        src.ID,
		SourceMessageID: "external-first-owner-second",
		MessageType:     "email",
		SentAt:          sql.NullTime{Time: time.Date(2024, 5, 4, 12, 0, 0, 0, time.UTC), Valid: true},
		SenderID:        sql.NullInt64{Int64: coauthorID, Valid: true},
		Subject:         sql.NullString{String: "Envelope owner after external author", Valid: true},
	})
	require.NoError(err)
	require.NoError(st.ReplaceMessageRecipients(
		externalFirstMsgID, "from",
		[]int64{coauthorID, contactID}, []string{"Co-author", "Owner Alias"}))
	require.NoError(st.ReplaceMessageRecipients(
		externalFirstMsgID, "to", []int64{counterpartID}, []string{"Counterpart"}))
	_, err = st.DB().ExecContext(t.Context(), st.Rebind(`
		UPDATE message_recipients
		SET email_address = CASE participant_id
			WHEN ? THEN 'coauthor@example.org'
			WHEN ? THEN 'owner@example.com'
		END
		WHERE message_id = ? AND recipient_type = 'from'
	`), coauthorID, contactID, externalFirstMsgID)
	require.NoError(err, "record the external-first multi-address envelope")

	sourceNativeMsgID, err := st.UpsertMessage(&store.Message{
		ConversationID:  convID,
		SourceID:        src.ID,
		SourceMessageID: "source-native-external-first",
		MessageType:     "email",
		SentAt:          sql.NullTime{Time: time.Date(2024, 5, 5, 12, 0, 0, 0, time.UTC), Valid: true},
		SenderID:        sql.NullInt64{Int64: coauthorID, Valid: true},
		Subject:         sql.NullString{String: "Source-native sender before owner envelope", Valid: true},
		IsFromMe:        true,
	})
	require.NoError(err)
	require.NoError(st.ReplaceMessageRecipients(
		sourceNativeMsgID, "from",
		[]int64{coauthorID, contactID}, []string{"Co-author", "Owner Alias"}))
	require.NoError(st.ReplaceMessageRecipients(
		sourceNativeMsgID, "to", []int64{counterpartID}, []string{"Counterpart"}))
	_, err = st.DB().ExecContext(t.Context(), st.Rebind(`
		UPDATE message_recipients
		SET email_address = CASE participant_id
			WHEN ? THEN 'coauthor@example.org'
			WHEN ? THEN 'owner@example.com'
		END
		WHERE message_id = ? AND recipient_type = 'from'
	`), coauthorID, contactID, sourceNativeMsgID)
	require.NoError(err, "record the source-native multi-address envelope")
	require.NoError(st.Close())

	result, err := buildCache(t.Context(), dbPath, analyticsDir, false)
	require.NoError(err, "buildCache")
	require.False(result.Skipped, "buildCache unexpectedly skipped")

	duckdb, err := sql.Open("duckdb", "")
	require.NoError(err)
	defer func() { _ = duckdb.Close() }()

	ownerPattern := filepath.Join(analyticsDir, "owner_participants", "*.parquet")
	var contactRows int
	require.NoError(duckdb.QueryRowContext(
		t.Context(),
		`SELECT COUNT(*) FROM read_parquet(?) WHERE participant_id = ?`,
		ownerPattern, contactID).Scan(&contactRows))
	assert.Equal(0, contactRows,
		"a participant with its own primary email must not resolve as owner via an email identifier")

	var aliasRows int
	require.NoError(duckdb.QueryRowContext(
		t.Context(),
		`SELECT COUNT(*) FROM read_parquet(?) WHERE source_id = ? AND participant_id = ?`,
		ownerPattern, src.ID, aliasOnlyID).Scan(&aliasRows))
	assert.Equal(1, aliasRows,
		"an email-less participant still resolves as owner via its email identifier")

	msgPattern := filepath.Join(analyticsDir, "messages", "**", "*.parquet")
	var inboundIsFromMe, outboundIsFromMe, envelopeOutboundIsFromMe bool
	var externalFirstIsFromMe, sourceNativeIsFromMe bool
	var externalFirstOwnerID, sourceNativeOwnerID int64
	require.NoError(duckdb.QueryRowContext(
		t.Context(),
		`SELECT is_from_me FROM read_parquet(?, hive_partitioning=true) WHERE id = ?`,
		msgPattern, inboundMsgID).Scan(&inboundIsFromMe))
	require.NoError(duckdb.QueryRowContext(
		t.Context(),
		`SELECT is_from_me FROM read_parquet(?, hive_partitioning=true) WHERE id = ?`,
		msgPattern, outboundMsgID).Scan(&outboundIsFromMe))
	require.NoError(duckdb.QueryRowContext(
		t.Context(),
		`SELECT is_from_me FROM read_parquet(?, hive_partitioning=true) WHERE id = ?`,
		msgPattern, envelopeOutboundMsgID).Scan(&envelopeOutboundIsFromMe))
	require.NoError(duckdb.QueryRowContext(t.Context(), `
		SELECT is_from_me, owner_participant_id
		FROM read_parquet(?, hive_partitioning=true)
		WHERE id = ?
	`, msgPattern, externalFirstMsgID).Scan(&externalFirstIsFromMe, &externalFirstOwnerID))
	require.NoError(duckdb.QueryRowContext(t.Context(), `
		SELECT is_from_me, owner_participant_id
		FROM read_parquet(?, hive_partitioning=true)
		WHERE id = ?
	`, msgPattern, sourceNativeMsgID).Scan(&sourceNativeIsFromMe, &sourceNativeOwnerID))
	assert.False(inboundIsFromMe,
		"the contact's mail stays inbound, agreeing with the owner dataset")
	assert.True(outboundIsFromMe,
		"the merged participant's owner-alias envelope must make its message outbound")
	assert.True(envelopeOutboundIsFromMe,
		"the matching owner envelope must make a null-sender message outbound")
	assert.True(externalFirstIsFromMe,
		"the matching second envelope must make the external-first message outbound")
	assert.Equal(contactID, externalFirstOwnerID,
		"envelope-derived attribution must select the matching owner participant")
	assert.True(sourceNativeIsFromMe,
		"the source-native outbound signal must remain authoritative")
	assert.Equal(coauthorID, sourceNativeOwnerID,
		"source-native attribution must retain sender_id priority")

	activityPattern := filepath.Join(analyticsDir, "relationship_activity", "**", "*.parquet")
	var inboundSenderIsOwner, outboundSenderIsOwner, outboundCoauthorIsOwner bool
	var envelopeOwnerIsOwner, envelopeCoauthorIsOwner bool
	var externalFirstOwnerIsOwner, externalFirstCoauthorIsOwner bool
	var sourceNativeOwnerIsOwner, sourceNativeCoauthorIsOwner bool
	require.NoError(duckdb.QueryRowContext(t.Context(), `
		SELECT bool_or(is_owner)
		FROM read_parquet(?, hive_partitioning=true)
		WHERE message_id = ? AND canonical_id = ? AND is_sender
	`, activityPattern, inboundMsgID, contactID).Scan(&inboundSenderIsOwner))
	require.NoError(duckdb.QueryRowContext(t.Context(), `
		SELECT bool_or(is_owner)
		FROM read_parquet(?, hive_partitioning=true)
		WHERE message_id = ? AND canonical_id = ? AND is_sender
	`, activityPattern, outboundMsgID, contactID).Scan(&outboundSenderIsOwner))
	require.NoError(duckdb.QueryRowContext(t.Context(), `
		SELECT bool_or(is_owner)
		FROM read_parquet(?, hive_partitioning=true)
		WHERE message_id = ? AND canonical_id = ? AND is_author
	`, activityPattern, outboundMsgID, coauthorID).Scan(&outboundCoauthorIsOwner))
	require.NoError(duckdb.QueryRowContext(t.Context(), `
		SELECT bool_or(is_owner)
		FROM read_parquet(?, hive_partitioning=true)
		WHERE message_id = ? AND canonical_id = ? AND is_author
	`, activityPattern, envelopeOutboundMsgID, contactID).Scan(&envelopeOwnerIsOwner))
	require.NoError(duckdb.QueryRowContext(t.Context(), `
		SELECT bool_or(is_owner)
		FROM read_parquet(?, hive_partitioning=true)
		WHERE message_id = ? AND canonical_id = ? AND is_author
	`, activityPattern, envelopeOutboundMsgID, coauthorID).Scan(&envelopeCoauthorIsOwner))
	require.NoError(duckdb.QueryRowContext(t.Context(), `
		SELECT bool_or(is_owner)
		FROM read_parquet(?, hive_partitioning=true)
		WHERE message_id = ? AND canonical_id = ? AND is_author
	`, activityPattern, externalFirstMsgID, contactID).Scan(&externalFirstOwnerIsOwner))
	require.NoError(duckdb.QueryRowContext(t.Context(), `
		SELECT bool_or(is_owner)
		FROM read_parquet(?, hive_partitioning=true)
		WHERE message_id = ? AND canonical_id = ? AND is_author
	`, activityPattern, externalFirstMsgID, coauthorID).Scan(&externalFirstCoauthorIsOwner))
	require.NoError(duckdb.QueryRowContext(t.Context(), `
		SELECT bool_or(is_owner)
		FROM read_parquet(?, hive_partitioning=true)
		WHERE message_id = ? AND canonical_id = ? AND is_author
	`, activityPattern, sourceNativeMsgID, contactID).Scan(&sourceNativeOwnerIsOwner))
	require.NoError(duckdb.QueryRowContext(t.Context(), `
		SELECT bool_or(is_owner)
		FROM read_parquet(?, hive_partitioning=true)
		WHERE message_id = ? AND canonical_id = ? AND is_author
	`, activityPattern, sourceNativeMsgID, coauthorID).Scan(&sourceNativeCoauthorIsOwner))
	assert.False(inboundSenderIsOwner,
		"the merged participant must remain a counterpart on its inbound primary envelope")
	assert.True(outboundSenderIsOwner,
		"the same participant must be the owner when it sends through the owner alias")
	assert.False(outboundCoauthorIsOwner,
		"an external co-author must remain a counterpart when sender_id identifies the owner")
	assert.True(envelopeOwnerIsOwner,
		"the matching envelope participant must be the message-relative owner")
	assert.False(envelopeCoauthorIsOwner,
		"an unmatched co-author must remain a counterpart when sender_id is null")
	assert.True(externalFirstOwnerIsOwner,
		"the matching second envelope participant must carry ownership")
	assert.False(externalFirstCoauthorIsOwner,
		"the first external author must remain a counterpart for envelope attribution")
	assert.False(sourceNativeOwnerIsOwner,
		"the matching envelope must not override source-native sender ownership")
	assert.True(sourceNativeCoauthorIsOwner,
		"the source-native sender must carry ownership")

	engine, err := query.NewDuckDBEngine(t.Context(), analyticsDir, "", nil)
	require.NoError(err)
	defer func() { require.NoError(engine.Close()) }()

	explored, err := engine.Explore(t.Context(), query.ExploreRequest{
		Page: query.PageSpec{Limit: 10},
	})
	require.NoError(err)
	require.Len(explored.Rows, 5)
	counterpartsByTitle := make(map[string]*int64, len(explored.Rows))
	for _, row := range explored.Rows {
		counterpartsByTitle[row.Title] = row.CounterpartParticipantID
	}
	require.NotNil(counterpartsByTitle["From contact"])
	assert.Equal(contactID, *counterpartsByTitle["From contact"],
		"the inbound primary-envelope sender remains the counterpart")
	require.NotNil(counterpartsByTitle["From owner alias"])
	assert.Equal(coauthorID, *counterpartsByTitle["From owner alias"],
		"the outbound external co-author must remain eligible as the counterpart")
	require.NotNil(counterpartsByTitle["From matched owner envelope"])
	assert.Equal(coauthorID, *counterpartsByTitle["From matched owner envelope"],
		"the null-sender external co-author must remain eligible as the counterpart")
	require.NotNil(counterpartsByTitle["Envelope owner after external author"])
	assert.Equal(coauthorID, *counterpartsByTitle["Envelope owner after external author"],
		"the external first author must remain the envelope-derived counterpart")
	require.NotNil(counterpartsByTitle["Source-native sender before owner envelope"])
	assert.Equal(contactID, *counterpartsByTitle["Source-native sender before owner envelope"],
		"the matching envelope participant remains a counterpart for source-native attribution")
}

func TestSourceAttributionChangeRebuildsCachedOwner(t *testing.T) {
	for _, upgrade := range []bool{false, true} {
		name := "fresh"
		if upgrade {
			name = "upgrade"
		}
		t.Run(name, func(t *testing.T) {
			require := require.New(t)
			assert := assert.New(t)
			dbPath := filepath.Join(t.TempDir(), "msgvault.db")
			analyticsDir := filepath.Join(t.TempDir(), "analytics")
			st := testutil.NewSQLiteTestStoreAt(t, dbPath)
			src, err := st.GetOrCreateSource("test", "synthetic@example.test")
			require.NoError(err)
			conv, err := st.EnsureConversationWithType(src.ID, "thread", "email_thread", "Synthetic")
			require.NoError(err)
			sender, err := st.EnsureParticipant("sender@example.test", "Sender", "example.test")
			require.NoError(err)
			envelope, err := st.EnsureParticipant("envelope@example.test", "Envelope", "example.test")
			require.NoError(err)
			require.NoError(st.AddAccountIdentity(src.ID, "sender@example.test", "manual"))
			require.NoError(st.AddAccountIdentity(src.ID, "envelope@example.test", "manual"))
			msg := &store.Message{ConversationID: conv, SourceID: src.ID,
				SourceMessageID: "message", MessageType: "email",
				SenderID: sql.NullInt64{Int64: sender, Valid: true},
				SentAt:   sql.NullTime{Time: time.Date(2025, 1, 1, 12, 0, 0, 0, time.UTC), Valid: true}}
			id, err := st.PersistMessage(&store.MessagePersistData{Message: msg,
				Recipients: []store.RecipientSet{{Type: "from", ParticipantIDs: []int64{envelope},
					DisplayNames: []string{"Envelope"}, EmailAddresses: []string{"envelope@example.test"}}}})
			require.NoError(err)
			if upgrade {
				_, err = st.DB().ExecContext(t.Context(), `
                    DROP TRIGGER trg_cache_message_facts_update;
                    CREATE TRIGGER trg_cache_message_facts_update
                    AFTER UPDATE OF sender_id, is_from_me, has_attachments, attachment_count
                    ON messages FOR EACH ROW
                    WHEN OLD.sender_id IS NOT NEW.sender_id OR OLD.is_from_me IS NOT NEW.is_from_me
                        OR OLD.has_attachments IS NOT NEW.has_attachments
                        OR OLD.attachment_count IS NOT NEW.attachment_count BEGIN
                        INSERT INTO cache_related_change_journal (dataset, message_id)
                        VALUES ('message_facts', NEW.id);
                    END;
                    DELETE FROM applied_migrations WHERE name = 'cache_message_source_attribution';
                `)
				require.NoError(err)
			}
			_, err = buildCache(t.Context(), dbPath, analyticsDir, true)
			require.NoError(err)
			db, err := sql.Open("duckdb", "")
			require.NoError(err)
			t.Cleanup(func() { _ = db.Close() })
			var cachedOwner int64
			require.NoError(db.QueryRowContext(t.Context(), `SELECT owner_participant_id FROM read_parquet(?, hive_partitioning=true) WHERE id = ?`,
				filepath.Join(analyticsDir, "messages", "**", "*.parquet"), id).Scan(&cachedOwner))
			require.Equal(envelope, cachedOwner)
			msg.IsFromMe = true
			_, err = st.UpsertMessage(msg)
			require.NoError(err)
			var sourceNative, effective bool
			require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT source_is_from_me, is_from_me FROM messages WHERE id = ?`, id).Scan(&sourceNative, &effective))
			require.True(sourceNative)
			require.True(effective)
			if upgrade {
				require.False(cacheNeedsBuild(dbPath, analyticsDir).NeedsBuild,
					"legacy trigger misses source-only attribution changes")
				require.NoError(st.InitSchema())
			}
			stale := cacheNeedsBuild(dbPath, analyticsDir)
			assert.True(stale.NeedsBuild)
			assert.True(stale.FullRebuild)
			automatic, err := buildCacheAuto(t.Context(), dbPath, analyticsDir)
			require.NoError(err)
			assert.False(automatic.Skipped)
			var refreshedOwner int64
			require.NoError(db.QueryRowContext(t.Context(), `SELECT owner_participant_id FROM read_parquet(?, hive_partitioning=true) WHERE id = ?`,
				filepath.Join(analyticsDir, "messages", "**", "*.parquet"), id).Scan(&refreshedOwner))
			assert.Equal(sender, refreshedOwner)
			require.NoError(st.InitSchema())
			assert.False(cacheNeedsBuild(dbPath, analyticsDir).NeedsBuild,
				"reopening an upgraded archive must not invalidate its cache again")
			msg.IsFromMe = false
			_, err = st.UpsertMessage(msg)
			require.NoError(err)
			assert.True(cacheNeedsBuild(dbPath, analyticsDir).FullRebuild,
				"the installed trigger must also capture later source attribution edits")
		})
	}
}

func TestBuildCache_PeopleAfterMergeAndUnlink(t *testing.T) {
	for _, action := range []string{"merge and reverse", "save and unlink"} {
		t.Run(action, func(t *testing.T) {
			t.Parallel()
			require := require.New(t)
			ctx := t.Context()
			path := filepath.Join(t.TempDir(), "msgvault.db")
			dir := t.TempDir()
			st := testutil.NewSQLiteTestStoreAt(t, path)
			src, err := st.GetOrCreateSource("gmail", "owner@example.com")
			require.NoError(err)
			a, err := st.EnsureParticipant("alice@example.com", "Alice", "example.com")
			require.NoError(err)
			b, err := st.EnsureParticipant("alice@home.example", "Alice Home", "home.example")
			require.NoError(err)
			id, err := st.PersistMessage(&store.MessagePersistData{
				Message: &store.Message{SourceID: src.ID, SourceMessageID: "shared", MessageType: "email",
					SentAt: sql.NullTime{Time: time.Now(), Valid: true}},
				Conversation: &store.ConversationPersistData{SourceConversationID: "thread", ConversationType: "email"},
			})
			require.NoError(err)
			require.NoError(st.ReplaceMessageRecipients(id, "from", []int64{a}, []string{"Alice"}))
			require.NoError(st.ReplaceMessageRecipients(id, "to", []int64{b}, []string{"Alice Home"}))

			checkRows := func(want int) {
				t.Helper()
				_, err := buildCacheAuto(ctx, path, dir)
				require.NoError(err)
				engine, err := query.NewArchiveDuckDBEngine(ctx, dir)
				require.NoError(err)
				defer func() { _ = engine.Close() }()
				people, err := engine.SearchPeople(ctx, query.PersonSearchRequest{Query: "alice", Page: query.PageSpec{Limit: 10}})
				require.NoError(err)
				require.Len(people.Rows, want)
				for _, row := range people.Rows {
					require.Equal(int64(1), row.ActivityCount)
				}
			}
			if action == "save and unlink" {
				_, err = st.LinkParticipants(a, b)
				require.NoError(err)
				_, _, err = st.CreatePersonFromParticipant(a)
				require.NoError(err)
				checkRows(1)
				_, err = st.UnlinkParticipants(a, b)
				require.NoError(err)
			} else {
				first, _, err := st.CreatePersonFromParticipant(a)
				require.NoError(err)
				second, _, err := st.CreatePersonFromParticipant(b)
				require.NoError(err)
				merged, err := st.MergePersonsContext(ctx, store.PersonMergeRequest{
					SurvivorID: first.ID, AbsorbedID: second.ID,
					ExpectedSurvivorRevision: first.Revision, ExpectedAbsorbedRevision: second.Revision,
					IdempotencyKey: "merge", Actor: "test",
				})
				require.NoError(err)
				checkRows(1)
				_, err = st.SplitPersonMergeContext(ctx, store.PersonSplitRequest{
					SourcePersonID: first.ID, MergeID: merged.Merge.ID, ParticipantIDs: []int64{b},
					ExpectedSourceRevision: merged.Person.Revision, IdempotencyKey: "split", Actor: "test",
				})
				require.NoError(err)
			}
			checkRows(2)
		})
	}
}
