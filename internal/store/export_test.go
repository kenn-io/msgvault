package store

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/personenrichment"
)

// ParseDBTime is exported for testing unexported timestamp parsing behavior.
var ParseDBTime = parseDBTime

// DBPathForTest returns the backend address used by a Store so an integration
// test can open a second independent handle to the same isolated database.
func DBPathForTest(s *Store) string {
	return s.dbPath
}

// RefreshPhoneSenderFTSPagesForTest is RefreshPhoneSenderFTSContext with a
// small page.
func RefreshPhoneSenderFTSPagesForTest(ctx context.Context, s *Store, phone, messageType string, pageSize int) error {
	return s.refreshPhoneSenderFTSPages(ctx, phone, messageType, pageSize)
}

var pgTestStore func(*testing.T) *Store

// SetPGTestStoreForTest lets package store_test provide testutil's clone fixture,
// which internal tests can't import because testutil imports store.
func SetPGTestStoreForTest(f func(*testing.T) *Store) {
	pgTestStore = f
}

// sqliteTestStoreAt clones testutil's initialized SQLite template to a new
// path and closes the store on cleanup. Replaying InitSchema per test costs
// several times more; keep that for tests of InitSchema and migrations.
var sqliteTestStoreAt func(t *testing.T, dbPath string) *Store

// sqliteTestStore returns testutil's reused SQLite archive. Prefer it to
// sqliteTestStoreAt unless the test needs the path or changes the schema.
var sqliteTestStore func(t *testing.T) *Store

// SetSQLiteTestStoreForTest is SetPGTestStoreForTest for SQLite fixtures.
func SetSQLiteTestStoreForTest(at func(t *testing.T, dbPath string) *Store, reused func(t *testing.T) *Store) {
	sqliteTestStoreAt, sqliteTestStore = at, reused
}

// EmptyArchiveForTest removes every account, message, person and participant,
// so table tests whose cases each need an empty archive can share one store.
// Opening another store costs far more than these deletes. Settings, seeded
// catalogs and spent row IDs stay, so use a new store for tests of those.
func EmptyArchiveForTest(t *testing.T, s *Store) {
	t.Helper()
	for _, table := range []string{
		// Merge records name a person or source without a cascade. PostgreSQL
		// checks that as it deletes each of those, so they must go first.
		"person_merge_rows", "person_merge_participants", "person_splits", "person_merges",
		"source_merges", "source_merge_messages", "source_merge_conversations",
		"source_merge_attachments", "source_settings",
		"sources", "identity_match_candidates", "persons", "participants",
	} {
		_, err := s.db.ExecContext(t.Context(), `DELETE FROM `+table)
		require.NoErrorf(t, err, "empty %s", table)
	}
}

// MessagesTableColumns returns the live column names of the messages table on
// whichever backend the store uses. Test-only: it exists so
// TestMessagesColumnClassificationIsExhaustive can compare the real table
// against MessagesContentColumns + MessagesNonContentColumns. No production
// caller reads the schema this way, so it stays out of the package's API.
func MessagesTableColumns(s *Store) ([]string, error) {
	q := `SELECT name FROM pragma_table_info('messages')`
	if s.IsPostgreSQL() {
		q = `SELECT column_name FROM information_schema.columns
		     WHERE table_name = 'messages' AND table_schema = current_schema()
		     ORDER BY ordinal_position`
	}
	rows, err := s.db.Query(q)
	if err != nil {
		return nil, fmt.Errorf("read messages columns: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var cols []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, fmt.Errorf("scan messages column: %w", err)
		}
		cols = append(cols, name)
	}
	return cols, rows.Err()
}

func (s *Store) SetEmailReplyBatchSizeForTest(size int) {
	s.emailReplyBatchSizeOverride = size
}

// SetFilenameCandidateLimitsForTest keeps the posting and distinct-ID boundaries independent.
func (s *Store) SetFilenameCandidateLimitsForTest(candidates, postings, page int) {
	s.filenameCandidateLimitOverride = candidates
	s.filenamePostingLimitOverride = postings
	s.filenamePostingPageOverride = page
}

func (s *Store) SetFilenameProvenanceLimitForTest(limit int) {
	s.filenameProvenanceLimitOverride = limit
}

// SetFTS5AvailableForTest flips the cached availability flag. Tests use this
// to exercise the guarantee that RebuildFTS works even when FTS5 looks
// unavailable — the symptom that motivates a rebuild in the first place.
func SetFTS5AvailableForTest(s *Store, v bool) {
	s.setFTS5Available(v)
}

// SetSenderRepairMessageLockHookForTest pauses sender repair immediately after
// it has acquired the message-level recipient-write lock.
func (s *Store) SetSenderRepairMessageLockHookForTest(fn func()) {
	s.senderRepairMessageLockHook = fn
}

// SetCardDAVConflictResolutionSnapshotHookForTest pauses keep-remote after its
// unlocked routing snapshot and before the ordered resolution transaction.
func (s *Store) SetCardDAVConflictResolutionSnapshotHookForTest(fn func()) {
	s.cardDAVConflictResolveSnapshotHook = fn
}

// SetBackfillFTSBatchErrHookForTest installs (or, with nil, clears) the
// test-only hook that forces backfillFTSBatch to fail for a chosen id range.
// Tests use it to deterministically trigger backfillFTSRowByRow's
// skip-the-bad-row-and-continue fallback. Returns a restore func that clears
// the hook, so callers can defer it.
//
// Scoped to this Store: other Stores migrating concurrently in the same test
// binary — test fixtures build their schemas in the background — must not see
// this test's injected failure.
func (s *Store) SetBackfillFTSBatchErrHookForTest(fn func(fromID, toID int64) error) func() {
	s.backfillFTSBatchErrHook = fn
	return func() { s.backfillFTSBatchErrHook = nil }
}

// SetContentChangedBackfillBatchHookForTest installs (or, with nil, clears) the
// test-only hook consulted before each content_changed_at backfill batch, with
// that batch's first and last id (inclusive). A non-nil return from it aborts
// the backfill at that batch boundary, which is how a test interrupts an upgrade
// between two committed batches; counting the calls is how a test measures the
// transactions an archive's shape costs. Returns a restore func that clears the
// hook, so callers can defer it.
//
// Scoped to this Store; see SetBackfillFTSBatchErrHookForTest.
func (s *Store) SetContentChangedBackfillBatchHookForTest(fn func(fromID, toID int64) error) func() {
	s.contentChangedBackfillBatchHook = fn
	return func() { s.contentChangedBackfillBatchHook = nil }
}

// SetActivityContactLockChunkForTest overrides the per-query person lock chunk
// size for RecomputeContactStateContext in tests.
func (s *Store) SetActivityContactLockChunkForTest(size int) {
	s.activityContactLockChunkOverride = size
}

// SetLoopChunkConversationsForTest changes how many conversations load together.
func (s *Store) SetLoopChunkConversationsForTest(size int) {
	s.loopChunkConversationsOverride = max(0, size)
}

// SetDocbankAttachmentPageSizeForTest overrides the page size for
// SendingDocbankAttachments in tests.
func (s *Store) SetDocbankAttachmentPageSizeForTest(size int) {
	s.docbankAttachmentPageSizeOverride = size
}

// SetDirectoryInitialChunkForTest changes the first batch of raw directory candidates.
func (s *Store) SetDirectoryInitialChunkForTest(size int) {
	s.directoryInitialChunkOverride = size
}

// SetPersonTierPageSizeForTest changes the number of people read per tier preview page.
func (s *Store) SetPersonTierPageSizeForTest(size int) {
	s.personTierPageSizeOverride = size
}

// SetEmploymentPageSizeForTest changes the default size of paged employment queries.
func (s *Store) SetEmploymentPageSizeForTest(size int) {
	s.employmentPageSizeOverride = size
}

// SetMaxSenderRelationshipMessagesForTest overrides the outbound candidate
// inspection budget for SenderRelationships in tests.
func (s *Store) SetMaxSenderRelationshipMessagesForTest(limit int) {
	s.maxSenderRelationshipMessagesOverride = limit
}

// SetContentChangedBackfillBatchSizeForTest shrinks how many rows one backfill
// batch stamps, so a test can span several batches over a handful of rows.
// Returns a restore func that puts the production value back, so callers can
// defer it.
//
// Scoped to this Store; see SetBackfillFTSBatchErrHookForTest.
func (s *Store) SetContentChangedBackfillBatchSizeForTest(n int64) func() {
	prev := s.contentChangedBackfillBatchSizeOverride
	s.contentChangedBackfillBatchSizeOverride = n
	return func() { s.contentChangedBackfillBatchSizeOverride = prev }
}

// SetGmailSnippetUnescapeBatchHookForTest installs a per-Store hook consulted
// before each Gmail snippet unescape batch updates rows, with that batch's
// first and last candidate ID (inclusive).
func (s *Store) SetGmailSnippetUnescapeBatchHookForTest(fn func(fromID, toID int64) error) func() {
	s.gmailSnippetUnescapeBatchHook = fn
	return func() { s.gmailSnippetUnescapeBatchHook = nil }
}

// SetGmailSnippetUnescapeBatchSizeForTest overrides the per-batch candidate
// limit for the Gmail snippet unescape migration on this Store.
func (s *Store) SetGmailSnippetUnescapeBatchSizeForTest(n int) func() {
	prev := s.gmailSnippetUnescapeBatchSizeOverride
	s.gmailSnippetUnescapeBatchSizeOverride = n
	return func() { s.gmailSnippetUnescapeBatchSizeOverride = prev }
}

// SetInitSchemaWindowHookForTest installs (or, with nil, clears) the test-only
// hook that fires inside InitSchema after the content_changed_at backfill has
// recorded itself and while the remaining index builds are still pending. Tests
// use it to perform a real INSERT exactly where a concurrent writer used to lose
// its watermark. Returns a restore func, so callers can defer it.
//
// Scoped to this Store; see SetBackfillFTSBatchErrHookForTest. This one is the
// reason the seams are per-Store at all: it calls back into the installing
// test's own Store, so a concurrent fixture build firing it would write through
// a Store the test had already closed.
func (s *Store) SetInitSchemaWindowHookForTest(fn func()) func() {
	s.initSchemaWindowHook = fn
	return func() { s.initSchemaWindowHook = nil }
}

// SetAttributeSeedReadHookForTest installs a hook after both identities for a
// seeded definition have been read but before reconciliation starts. Tests use
// it to make two real callers enter the same missing-seed race. Returns a
// restore func that clears the hook.
func (s *Store) SetAttributeSeedReadHookForTest(fn func(slug string)) func() {
	s.attributeSeedReadHook = fn
	return func() { s.attributeSeedReadHook = nil }
}

// SetRelationshipSeedReadHookForTest installs a hook after a seeded
// relationship type has been read but before reconciliation starts. Tests use
// it to make two real callers enter the same missing-seed race. Returns a
// restore func that clears the hook.
func (s *Store) SetRelationshipSeedReadHookForTest(fn func(slug string)) func() {
	s.relationshipSeedReadHook = fn
	return func() { s.relationshipSeedReadHook = nil }
}

// SetOrganizationProfileRootReadHookForTest installs a hook between the profile
// root read and its child reads. Returns a restore func that clears the hook.
func (s *Store) SetOrganizationProfileRootReadHookForTest(fn func()) func() {
	s.organizationProfileRootReadHook = fn
	return func() { s.organizationProfileRootReadHook = nil }
}

// SetAttachmentRoleRepairPreparedHookForTest installs a hook after historical
// MIME evidence has been prepared but before the repair transaction begins.
// Tests use it to reproduce a concurrent resync that changes attachment bytes.
func (s *Store) SetAttachmentRoleRepairPreparedHookForTest(fn func()) func() {
	s.attachmentRoleRepairPreparedHook = fn
	return func() { s.attachmentRoleRepairPreparedHook = nil }
}

// SetListIDRepairBeforeApplyHookForTest installs a hook before List-Id repair
// begins its maintenance transaction.
// Tests use it to reproduce a concurrent raw-MIME resync without stubbing the
// database writer or fighting a SQLite reader lock.
func (s *Store) SetListIDRepairBeforeApplyHookForTest(fn func()) func() {
	s.listIDRepairBeforeApplyHook = fn
	return func() { s.listIDRepairBeforeApplyHook = nil }
}

// SetListIDRepairAfterScanMutationForTest runs a real raw-MIME and List-Id
// replacement on the repair transaction after a candidate has been decoded and
// before its conditional fingerprint update. It keeps SQLite race coverage in
// one transaction, avoiding an impossible competing-writer lock interleaving.
func (s *Store) SetListIDRepairAfterScanMutationForTest(
	fn func(messageID int64, replaceRawAndListID func([]byte, string) error) error,
) func() {
	s.listIDRepairAfterScanHook = func(
		ctx context.Context, tx *loggedTx, updates []listIDRepairUpdate,
	) error {
		for _, update := range updates {
			if err := fn(update.row.id, func(rawData []byte, listID string) error {
				if _, err := tx.ExecContext(ctx,
					`UPDATE message_raw SET raw_data = ?, compression = NULL WHERE message_id = ?`, rawData, update.row.id); err != nil {
					return err
				}
				_, err := tx.ExecContext(ctx,
					`UPDATE messages SET list_id = ? WHERE id = ?`, listID, update.row.id)
				return err
			}); err != nil {
				return err
			}
		}
		return nil
	}
	return func() { s.listIDRepairAfterScanHook = nil }
}

// SetListIDRepairAfterFingerprintLockHookForTest pauses after PostgreSQL has
// acquired the candidate's fingerprint lock and before its conditional update.
func (s *Store) SetListIDRepairAfterFingerprintLockHookForTest(fn func()) func() {
	s.listIDRepairAfterFingerprintLockHook = fn
	return func() { s.listIDRepairAfterFingerprintLockHook = nil }
}

// SetIMAPLabelRepairPerMessageHookForTest installs a hook called with each
// message's ID just before RepairIMAPSourceLabels processes it. Tests use it
// to cancel the context mid-repair without needing a source large enough to
// make cancellation a race.
func (s *Store) SetIMAPLabelRepairPerMessageHookForTest(fn func(messageID int64)) func() {
	s.imapLabelRepairPerMessageHook = fn
	return func() { s.imapLabelRepairPerMessageHook = nil }
}

// ReconcileMessageLabelsTxContextForTest runs the context-aware label
// reconciliation on its own transaction. The transaction is deliberately begun
// without ctx: BeginTx would otherwise reject a cancelled context first, and
// the test could not tell whether the statements inside carry ctx or not.
func ReconcileMessageLabelsTxContextForTest(
	ctx context.Context, s *Store, messageID int64, labelIDs []int64, replace bool,
) error {
	return s.withTxContext(ctx, func(tx *loggedTx) error {
		_, err := s.reconcileMessageLabelsTxContext(ctx, tx, messageID, labelIDs, replace)
		return err
	})
}

// SetIdentityMatchAcceptBeforeDecisionHookForTest pauses a user acceptance
// after its initial read and before its locked decision transaction.
func (s *Store) SetIdentityMatchAcceptBeforeDecisionHookForTest(fn func()) func() {
	s.identityMatchAcceptBeforeDecisionHook = fn
	return func() { s.identityMatchAcceptBeforeDecisionHook = nil }
}

func (s *Store) SetIdentityMatchReviewAfterDecisionHookForTest(fn func()) func() {
	s.identityMatchReviewAfterDecisionHook = fn
	return func() { s.identityMatchReviewAfterDecisionHook = nil }
}

// SetPersonOperationBeforeIdentityLockHookForTest installs a per-Store barrier
// immediately before merge and split transactions acquire the identity lock.
// Concurrency tests use it to prove every competing transaction is open and at
// the lock boundary before either is released.
func (s *Store) SetPersonOperationBeforeIdentityLockHookForTest(fn func()) func() {
	s.personOperationBeforeIdentityLockHook = fn
	return func() { s.personOperationBeforeIdentityLockHook = nil }
}

// SetSourceMergeAfterJournalCheckHookForTest pauses a merge after its initial
// idempotency lookup and before it acquires source execution locks.
func (s *Store) SetSourceMergeAfterJournalCheckHookForTest(fn func()) func() {
	s.sourceMergeAfterJournalCheckHook = fn
	return func() { s.sourceMergeAfterJournalCheckHook = nil }
}

// SetPersonMatchBlockingBeforeLockHookForTest runs fn after scoring candidate
// discovery has chosen its pairs and before each pair takes the identity lock.
func (s *Store) SetPersonMatchBlockingBeforeLockHookForTest(fn func()) func() {
	s.personMatchBlockingBeforeLockHook = fn
	return func() { s.personMatchBlockingBeforeLockHook = nil }
}

// SetPersonMergeAfterSnapshotHookForTest installs a barrier after a merge has
// captured its reversal snapshot but before it mutates referenced rows.
func (s *Store) SetPersonMergeAfterSnapshotHookForTest(fn func()) func() {
	s.personMergeAfterSnapshotHook = fn
	return func() { s.personMergeAfterSnapshotHook = nil }
}

// SetPersonEnrichmentBudgetBarrierForTest coordinates real concurrent budget
// reservations after counter creation and before their fixed-order locks.
func SetPersonEnrichmentBudgetBarrierForTest(s *Store, barrier func()) {
	s.personEnrichmentBudgetBarrier = barrier
}

// SetPersonEnrichmentRunBarrierForTest coordinates run-lock interleavings.
func SetPersonEnrichmentRunBarrierForTest(s *Store, barrier func(phase string)) {
	s.personEnrichmentRunBarrier = barrier
}

// SetEnsureConversationFastPathHookForTest runs hook between the existing
// conversation fast path's read and its write.
func SetEnsureConversationFastPathHookForTest(s *Store, hook func()) {
	s.ensureConversationFastPathHook = hook
}

// SetConversationPolicyBeforeClaimHookForTest runs hook inside a policy
// refresh's exclusive commit, after it read rooms and hints and before it
// claims the hints.
func SetConversationPolicyBeforeClaimHookForTest(s *Store, hook func()) {
	s.policyCommitBeforeClaimHook = hook
}

// SetPersonEnrichmentTxBarrierForTest coordinates person/work/attempt lock order.
func SetPersonEnrichmentTxBarrierForTest(s *Store, barrier func(phase string)) {
	s.personEnrichmentTxBarrier = barrier
}

// setPersonEnrichmentProviderIdentityBarrierForTest pauses one Store after its
// durable provider-identity key lock and before the ownership read.
func setPersonEnrichmentProviderIdentityBarrierForTest(
	s *Store, barrier func(phase string, tx *loggedTx),
) {
	s.personEnrichmentOwnershipBarrier = barrier
}

// ReservePersonEnrichmentBudgetForTest exercises the exact transaction-local
// reservation helper used by BeginAttempt without bypassing its counter logic.
func ReservePersonEnrichmentBudgetForTest(
	ctx context.Context, s *Store, start personenrichment.AttemptStart,
) error {
	return s.withTxContext(ctx, func(tx *loggedTx) error {
		policy, err := loadPersonEnrichmentBudgetPolicyTx(ctx, tx, start.ProfileFingerprint)
		if err != nil {
			return err
		}
		return s.reservePersonEnrichmentBudgetTx(ctx, tx, policy, start, s.personEnrichmentTime())
	})
}

func EnsurePersonEnrichmentBudgetCountersForTest(
	ctx context.Context, s *Store, start personenrichment.AttemptStart,
) error {
	return s.withTxContext(ctx, func(tx *loggedTx) error {
		return ensurePersonEnrichmentBudgetCountersTx(
			ctx, tx, start, s.personEnrichmentTime().Format("2006-01-02"),
		)
	})
}

type PersonEnrichmentAttemptCompletion = personEnrichmentAttemptCompletion

func CompletePersonEnrichmentAttemptForTest(
	ctx context.Context,
	s *Store,
	token personenrichment.LeaseToken,
	completion PersonEnrichmentAttemptCompletion,
) error {
	return s.completePersonEnrichmentAttemptContext(ctx, token, completion)
}

func RollbackPersonEnrichmentAttemptCompletionForTest(
	ctx context.Context,
	s *Store,
	token personenrichment.LeaseToken,
	completion PersonEnrichmentAttemptCompletion,
) error {
	errRollback := errors.New("rollback successful person enrichment completion")
	err := s.withTxContext(ctx, func(tx *loggedTx) error {
		if _, completeErr := s.completePersonEnrichmentAttemptTx(ctx, tx, token, completion); completeErr != nil {
			return completeErr
		}
		return errRollback
	})
	if errors.Is(err, errRollback) {
		return nil
	}
	return err
}

func (s *Store) SetCardDAVPublicationReviewBeforePersonLockHookForTest(fn func()) {
	s.cardDAVReviewPersonLockHook = fn
}

// RefreshSourceMessageAttributionForTest is the full-refresh oracle for targeted attribution.
func RefreshSourceMessageAttributionForTest(s *Store, sourceID int64) error {
	return s.withTxContext(context.Background(), func(tx *loggedTx) error {
		return refreshSourceMessageAttributionContext(context.Background(), tx, sourceID)
	})
}

// Owner-address SQL builders, exported for their isolation test.
var (
	OwnerEmailMatch      = ownerEmailMatch
	OwnerIdentifierMatch = ownerIdentifierMatch
	SenderOwnerFallback  = senderOwnerFallback
)

// TierOptionsAsOf reads person tier counts as of a fixed date, not today.
func TierOptionsAsOf(options PersonTierOptions, asOf time.Time) PersonTierOptions {
	options.asOf = asOf
	return options
}

// SetPersonTierRowPage sets the tier read page size and returns the restore func.
func SetPersonTierRowPage(n int) func() {
	old := personTierRowPage
	personTierRowPage = n
	return func() { personTierRowPage = old }
}

// LastSuccessfulSyncQueryForTest is the newest-completed-run lookup each
// incremental sync runs.
func LastSuccessfulSyncQueryForTest(filterByType bool) string {
	if filterByType {
		return lastSuccessfulSyncQuery("=")
	}
	return lastSuccessfulSyncQuery("")
}

// ApplyAcceptedIdentityMatchSnapshotForTest applies a previously read candidate.
func (s *Store) ApplyAcceptedIdentityMatchSnapshotForTest(ctx context.Context, candidate *IdentityMatchCandidate, actor string) error {
	_, _, _, err := s.applyAcceptedIdentityMatchCandidateContext(ctx, candidate, actor) //nolint:dogsled // This helper exposes only the error.
	return err
}

// RemoveSource removes a source the way production does, for tests that do not
// need the sync and packed-attachment results. testutil has the same helper for
// other packages.
func (s *Store) RemoveSource(sourceID int64) error {
	_, _, err := s.RemoveSourceSerialized(context.Background(), sourceID)
	return err
}

// SetScoringCandidatesPerClaimForTest limits the candidates that one judgment
// claim examines.
func (s *Store) SetScoringCandidatesPerClaimForTest(n int) { s.scoringCandidatesPerClaim = n }
