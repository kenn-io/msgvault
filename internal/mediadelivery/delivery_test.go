package mediadelivery_test

import (
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/msgvault/internal/attachmentpolicy"
	"go.kenn.io/msgvault/internal/mediadelivery"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/store/docbank"
	"go.kenn.io/msgvault/internal/testutil/mediafixture"
)

func TestBeeperMediaKeyChangeKeepsSharedDelivery(t *testing.T) {
	require, assert := require.New(t), assert.New(t)
	f := mediafixture.NewBeeperMedia(t)
	repo := docbank.New(f.Store)
	first := mediafixture.AddBeeperAudio(t, f.Store, f.Source.ID, f.ConvID, "first", strings.Repeat("a", 64))
	second := mediafixture.AddBeeperAudio(t, f.Store, f.Source.ID, f.ConvID, "second", first.Hash)
	a := first.Mapping("shared", "revision", "old-key")
	b := second.Mapping("shared", "revision", "old-key")
	mediafixture.RetainAudio(t, f.Store, a, "first-occurrence")
	mediafixture.RetainAudio(t, f.Store, b, "second-occurrence")
	// Make the old delivery due first without depending on clock precision.
	_, err := f.Store.DB().ExecContext(t.Context(), `UPDATE beeper_media_deliveries
		SET next_action_at = '2000-01-01 00:00:00' WHERE processing_key = 'old-key'`)
	require.NoError(err)
	a.ProcessingKey = "new-key"
	require.NoError(repo.ReconcileBeeperMediaMapping(t.Context(), a))
	mappings, err := repo.ListLiveBeeperMediaMappings(t.Context(), "shared", "old-key", 10)
	require.NoError(err)
	require.Len(mappings, 1)
	assert.Equal(b.OccurrenceRef, mappings[0].OccurrenceRef)
	assert.Equal("pending-artifact", mappings[0].ProcessingPhase)
}

func liveMessageIDs(t *testing.T, st *store.Store) []string {
	t.Helper()
	mappings, err := docbank.New(st).ListLiveBeeperMediaMappings(t.Context(), "live", "", 100)
	require.NoError(t, err)
	ids := []string{}
	for _, mapping := range mappings {
		ids = append(ids, mapping.SourceMessageID+"="+mapping.DocbankOccurrenceID)
	}
	return ids
}

func TestBeeperMediaOperationReplay(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	f := mediafixture.NewBeeperMedia(t)
	repo := docbank.New(f.Store)
	audio := mediafixture.AddBeeperAudio(t, f.Store, f.Source.ID, f.ConvID, "message-1", strings.Repeat("a", 64))
	mapping := audio.Mapping("destination-a", "revision-1", "processing-a")
	require.NoError(repo.ReconcileBeeperMediaMapping(t.Context(), mapping))

	operation, ok, err := repo.NextBeeperMediaOperation(t.Context(), mapping.DestinationKey, time.Now().UTC())
	require.NoError(err)
	require.True(ok)
	assert.Equal(mediadelivery.OperationRetain, operation.Kind)
	parsed, err := uuid.Parse(operation.OperationID)
	require.NoError(err)
	assert.Equal(uuid.Version(4), parsed.Version())
	first, err := repo.PrepareBeeperMediaOperation(t.Context(), operation)
	require.NoError(err)
	second, err := repo.PrepareBeeperMediaOperation(t.Context(), operation)
	require.NoError(err)
	assert.Equal(operation.OperationID, first.OperationID)
	assert.Equal(first, second)
	assert.Equal(mapping.OccurrenceJSON, first.FrozenRequestJSON)

	wrong := first
	wrong.OperationID = uuid.NewString()
	applied, err := repo.FinishBeeperMediaOperation(t.Context(), wrong, mediadelivery.Result{
		VaultUID: "vault", DocbankSourceID: "wrong", DocbankOccurrenceID: "wrong"})
	require.NoError(err)
	assert.False(applied)
	applied, err = repo.FinishBeeperMediaOperation(t.Context(), first, mediadelivery.Result{
		VaultUID: "vault", DocbankSourceID: "source", SourceVersionID: "version",
		ContentVersionID: "content", DocbankOccurrenceID: "occurrence", CoverageState: "unprocessed"})
	require.NoError(err)
	assert.True(applied)
	applied, err = repo.FinishBeeperMediaOperation(t.Context(), first, mediadelivery.Result{
		VaultUID: "vault", DocbankSourceID: "late", DocbankOccurrenceID: "late"})
	require.NoError(err)
	assert.False(applied)

	artifact, ok, err := repo.NextBeeperMediaOperation(t.Context(), mapping.DestinationKey, time.Now().UTC())
	require.NoError(err)
	require.True(ok)
	assert.Equal(mediadelivery.OperationArtifact, artifact.Kind)
	artifact.FrozenRequestJSON = `{"occurrence_id":"occurrence","sha256":"first"}`
	artifact.DocbankSourceID, artifact.DocbankOccurrenceID = "source", "occurrence"
	savedArtifact, err := repo.PrepareBeeperMediaOperation(t.Context(), artifact)
	require.NoError(err)
	artifact.FrozenRequestJSON = `{"occurrence_id":"other","sha256":"changed"}`
	replayed, err := repo.PrepareBeeperMediaOperation(t.Context(), artifact)
	require.NoError(err)
	assert.Equal(savedArtifact.OperationID, replayed.OperationID)
	assert.JSONEq(`{"occurrence_id":"occurrence","sha256":"first"}`, replayed.FrozenRequestJSON)
	applied, err = repo.FinishBeeperMediaOperation(t.Context(), replayed, mediadelivery.Result{SuppliedInputID: "input"})
	require.NoError(err)
	assert.True(applied)

	process, ok, err := repo.NextBeeperMediaOperation(t.Context(), mapping.DestinationKey, time.Now().UTC())
	require.NoError(err)
	require.True(ok)
	assert.Equal(mediadelivery.OperationProcess, process.Kind)
	assert.Equal("input", process.SuppliedInputID)
	assert.NotEqual(replayed.OperationID, process.OperationID)
	process.FrozenRequestJSON = `{"profile":"supplied-transcript","supplied_input_id":"input"}`
	process.SourceVersionID, process.ContentVersionID = "version", "content"
	process.DocbankOccurrenceID = "occurrence"
	process, err = repo.PrepareBeeperMediaOperation(t.Context(), process)
	require.NoError(err)
	assert.Equal("source", process.DocbankSourceID)
	applied, err = repo.FinishBeeperMediaOperation(t.Context(), process, mediadelivery.Result{
		JobID: "job", OperationState: "queued", CoverageState: "pending"})
	require.NoError(err)
	assert.True(applied)

	status, ok, err := repo.NextBeeperMediaOperation(t.Context(), mapping.DestinationKey, time.Now().UTC())
	require.NoError(err)
	require.True(ok)
	assert.Equal(mediadelivery.OperationStatus, status.Kind)
	assert.Equal(process.OperationID, status.OperationID)
	applied, err = repo.FinishBeeperMediaOperation(t.Context(), status, mediadelivery.Result{OperationState: "running"})
	require.NoError(err)
	assert.True(applied)
	// A rejected poll blocks the delivery but keeps its job for restart.
	applied, err = repo.FinishBeeperMediaOperation(t.Context(), status, mediadelivery.Result{ErrorCode: "unauthorized"})
	require.NoError(err)
	assert.True(applied)
	_, ok, err = repo.NextBeeperMediaOperation(t.Context(), mapping.DestinationKey, time.Now().UTC().Add(time.Hour))
	require.NoError(err)
	assert.False(ok)
	require.NoError(repo.ReconsiderBlockedBeeperMediaOperations(t.Context(), mapping.DestinationKey))
	resumed, ok, err := repo.NextBeeperMediaOperation(t.Context(), mapping.DestinationKey, time.Now().UTC())
	require.NoError(err)
	require.True(ok)
	assert.Equal(mediadelivery.OperationStatus, resumed.Kind)
	assert.Equal("job", resumed.JobID)
	assert.Equal(process.OperationID, resumed.OperationID)
	applied, err = repo.FinishBeeperMediaOperation(t.Context(), resumed, mediadelivery.Result{
		OperationState: "succeeded", CoverageState: "transcribed", Terminal: true})
	require.NoError(err)
	assert.True(applied)
	var phase, operationState, coverage string
	require.NoError(f.Store.DB().QueryRowContext(t.Context(), f.Store.Rebind(`
		SELECT phase, operation_state, coverage_state FROM beeper_media_deliveries
		WHERE destination_key = ? AND processing_key = ?`), mapping.DestinationKey, mapping.ProcessingKey).
		Scan(&phase, &operationState, &coverage))
	assert.Equal("done", phase)
	assert.Equal("succeeded", operationState)
	assert.Equal("transcribed", coverage)

	// A completion for a superseded revision cannot publish over the new one.
	other := mediafixture.AddBeeperAudio(t, f.Store, f.Source.ID, f.ConvID, "message-2", strings.Repeat("c", 64))
	old := other.Mapping("destination-a", "revision-old", "")
	require.NoError(repo.ReconcileBeeperMediaMapping(t.Context(), old))
	oldOperation, err := repo.PrepareBeeperMediaOperation(t.Context(), mediafixture.RetainOperation(old))
	require.NoError(err)
	newer := other.Mapping("destination-a", "revision-new", "")
	require.NoError(repo.ReconcileBeeperMediaMapping(t.Context(), newer))
	applied, err = repo.FinishBeeperMediaOperation(t.Context(), oldOperation, mediadelivery.Result{
		VaultUID: "vault", DocbankSourceID: "stale", DocbankOccurrenceID: "stale"})
	require.NoError(err)
	assert.False(applied)
	newOperation, err := repo.PrepareBeeperMediaOperation(t.Context(), mediafixture.RetainOperation(newer))
	require.NoError(err)
	assert.NotEqual(oldOperation.OperationID, newOperation.OperationID)
	var oldState, oldSource string
	require.NoError(f.Store.DB().QueryRowContext(t.Context(), f.Store.Rebind(`
		SELECT retention_state, source_id FROM beeper_media_occurrences
		WHERE destination_key = ? AND revision = ?`), "destination-a", "revision-old").Scan(&oldState, &oldSource))
	assert.Equal("revoked", oldState)
	assert.Empty(oldSource)
}

// TestBeeperMediaReconsiderBlocked reopens remote blocks at daemon start while
// local source gaps and revoked rows stay put.
func TestBeeperMediaReconsiderBlocked(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	f := mediafixture.NewBeeperMedia(t)
	repo := docbank.New(f.Store)
	finish := map[string]mediadelivery.Result{
		"remote":    {ErrorCode: "forbidden"},
		"codec":     {ErrorCode: "unsupported_media"},
		"source":    {ErrorCode: "source_changed"},
		"withdrawn": {ErrorCode: "no_live_occurrence", Revoked: true},
	}
	for i, name := range []string{"remote", "codec", "source", "withdrawn"} {
		audio := mediafixture.AddBeeperAudio(t, f.Store, f.Source.ID, f.ConvID, name, strings.Repeat(string(rune('a'+i)), 64))
		mapping := audio.Mapping("reconsider", "r1", "")
		require.NoError(repo.ReconcileBeeperMediaMapping(t.Context(), mapping))
		prepared, err := repo.PrepareBeeperMediaOperation(t.Context(), mediafixture.RetainOperation(mapping))
		require.NoError(err)
		applied, err := repo.FinishBeeperMediaOperation(t.Context(), prepared, finish[name])
		require.NoError(err)
		require.True(applied)
	}

	require.NoError(repo.ReconsiderBlockedBeeperMediaOperations(t.Context(), "reconsider"))
	rows, err := f.Store.DB().QueryContext(t.Context(), f.Store.Rebind(`
		SELECT source_message_id, retention_state, next_action_at IS NOT NULL
		FROM beeper_media_occurrences WHERE destination_key = ?`), "reconsider")
	require.NoError(err)
	defer func() { require.NoError(rows.Close()) }()
	states := map[string]string{}
	for rows.Next() {
		var message, state string
		var scheduled bool
		require.NoError(rows.Scan(&message, &state, &scheduled))
		states[message] = fmt.Sprintf("%s:%t", state, scheduled)
	}
	require.NoError(rows.Err())
	assert.Equal(map[string]string{
		"remote": "pending:true", "codec": "blocked:false", "source": "blocked:false", "withdrawn": "revoked:false",
	}, states)
	operation, ok, err := repo.NextBeeperMediaOperation(t.Context(), "reconsider", time.Now().UTC().Add(time.Hour))
	require.NoError(err)
	require.True(ok)
	assert.Equal("msgvault:remote", operation.OccurrenceRef)
}

// TestBeeperMediaUnsupportedDelivery retires a transcript delivery once no
// occurrence can supply its audio, and reopens it for a new source revision.
func TestBeeperMediaUnsupportedDelivery(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	f := mediafixture.NewBeeperMedia(t)
	repo := docbank.New(f.Store)
	shared, solo := strings.Repeat("a", 64), strings.Repeat("c", 64)
	first := mediafixture.AddBeeperAudio(t, f.Store, f.Source.ID, f.ConvID, "first", shared)
	second := mediafixture.AddBeeperAudio(t, f.Store, f.Source.ID, f.ConvID, "second", shared)
	remote := mediafixture.AddBeeperAudio(t, f.Store, f.Source.ID, f.ConvID, "remote", solo)
	finish := func(mapping mediadelivery.Mapping, code string) {
		t.Helper()
		prepared, err := repo.PrepareBeeperMediaOperation(t.Context(), mediafixture.RetainOperation(mapping))
		require.NoError(err)
		applied, err := repo.FinishBeeperMediaOperation(t.Context(), prepared, mediadelivery.Result{ErrorCode: code})
		require.NoError(err)
		require.True(applied)
	}
	deliveries := func() map[string]string {
		t.Helper()
		rows, err := f.Store.DB().QueryContext(t.Context(), f.Store.Rebind(`
			SELECT processing_key, phase, error_code, next_action_at IS NOT NULL
			FROM beeper_media_deliveries WHERE destination_key = ?`), "unsupported")
		require.NoError(err)
		defer func() { require.NoError(rows.Close()) }()
		result := map[string]string{}
		for rows.Next() {
			var key, phase, code string
			var scheduled bool
			require.NoError(rows.Scan(&key, &phase, &code, &scheduled))
			result[key] = fmt.Sprintf("%s:%s:%t", phase, code, scheduled)
		}
		require.NoError(rows.Err())
		return result
	}
	firstMapping := first.Mapping("unsupported", "r1", "shared-key")
	secondMapping := second.Mapping("unsupported", "r1", "shared-key")
	remoteMapping := remote.Mapping("unsupported", "r1", "solo-key")
	for _, mapping := range []mediadelivery.Mapping{firstMapping, secondMapping, remoteMapping} {
		require.NoError(docbank.New(f.Store).ReconcileBeeperMediaMapping(t.Context(), mapping))
	}

	// A pending sibling can still supply the audio, so the delivery waits.
	finish(firstMapping, "unsupported_media")
	assert.Equal("pending-artifact::true", deliveries()["shared-key"])

	// The last possible supplier's codec gap retires it; a remote block does not.
	finish(secondMapping, "unsupported_media")
	finish(remoteMapping, "forbidden")
	want := map[string]string{
		"shared-key": "blocked:unsupported_media:false", "solo-key": "pending-artifact::true",
	}
	assert.Equal(want, deliveries())

	// Restart and an unchanged rescan keep the retired delivery blocked.
	require.NoError(docbank.New(f.Store).ReconsiderBlockedBeeperMediaOperations(t.Context(), "unsupported"))
	require.NoError(docbank.New(f.Store).ReconcileBeeperMediaMapping(t.Context(), firstMapping))
	assert.Equal(want["shared-key"], deliveries()["shared-key"])

	// A changed source revision can supply the audio again.
	require.NoError(docbank.New(f.Store).ReconcileBeeperMediaMapping(t.Context(), first.Mapping("unsupported", "r2", "shared-key")))
	assert.Equal("pending-artifact::true", deliveries()["shared-key"])
}

func TestBeeperMediaWithdrawnDelivery(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	f := mediafixture.NewBeeperMedia(t)
	repo := docbank.New(f.Store)
	hash := strings.Repeat("a", 64)
	first := mediafixture.AddBeeperAudio(t, f.Store, f.Source.ID, f.ConvID, "first", hash)
	second := mediafixture.AddBeeperAudio(t, f.Store, f.Source.ID, f.ConvID, "second", hash)
	mappings := []mediadelivery.Mapping{
		first.Mapping("withdrawn", "r1", "shared-key"), second.Mapping("withdrawn", "r1", "shared-key"),
	}
	for _, mapping := range mappings {
		require.NoError(repo.ReconcileBeeperMediaMapping(t.Context(), mapping))
	}
	deliveryState := func() string {
		t.Helper()
		var phase, code string
		var scheduled bool
		require.NoError(f.Store.DB().QueryRowContext(t.Context(), f.Store.Rebind(`
			SELECT phase, error_code, next_action_at IS NOT NULL
			FROM beeper_media_deliveries WHERE destination_key = ? AND processing_key = ?`),
			"withdrawn", "shared-key").Scan(&phase, &code, &scheduled))
		return fmt.Sprintf("%s:%s:%t", phase, code, scheduled)
	}
	for i, mapping := range mappings {
		prepared, err := repo.PrepareBeeperMediaOperation(t.Context(), mediafixture.RetainOperation(mapping))
		require.NoError(err)
		require.NoError(f.Store.MarkMessageDeleted(f.Source.ID, mapping.SourceMessageID))
		applied, err := repo.FinishBeeperMediaOperation(t.Context(), prepared, mediadelivery.Result{
			ErrorCode: "no_live_occurrence", Revoked: true,
		})
		require.NoError(err)
		require.True(applied)
		if i == 0 {
			assert.Equal("pending-artifact::true", deliveryState(), "the pending sibling still supplies audio")
		}
	}
	assert.Equal("blocked:no_live_occurrence:false", deliveryState())
	require.NoError(repo.ReconsiderBlockedBeeperMediaOperations(t.Context(), "withdrawn"))
	assert.Equal("blocked:no_live_occurrence:false", deliveryState(), "a restart does not restore the source")

	// Restoring the same revision resumes its delivery and preserves its receipt path.
	require.NoError(f.Store.ClearMessageDeletedFromSource(f.Source.ID, first.SourceMessageID))
	mediafixture.RetainAudio(t, f.Store, mappings[0], "restored-occurrence")
	assert.Equal("pending-artifact::true", deliveryState())
	operation, ok, err := repo.NextBeeperMediaOperation(t.Context(), "withdrawn", time.Now().UTC())
	require.NoError(err)
	require.True(ok)
	assert.Equal(mediadelivery.OperationArtifact, operation.Kind)
}

func TestBeeperMediaRevocationLifecycle(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	f := mediafixture.NewBeeperMedia(t)
	repo := docbank.New(f.Store)
	audio := mediafixture.AddBeeperAudio(t, f.Store, f.Source.ID, f.ConvID, "superseded", strings.Repeat("a", 64))
	old := audio.Mapping("revocation", "old", "old-key")
	newer := audio.Mapping("revocation", "new", "new-key")
	require.NoError(repo.ReconcileBeeperMediaMapping(t.Context(), old))
	_, err := f.Store.DB().ExecContext(t.Context(), f.Store.Rebind(`
		UPDATE beeper_media_deliveries
		SET phase = 'pending-process', supplied_input_id = 'input-old',
		    next_action_at = CURRENT_TIMESTAMP
		WHERE destination_key = ? AND processing_key = ?`), old.DestinationKey, old.ProcessingKey)
	require.NoError(err)
	require.NoError(repo.ReconcileBeeperMediaMapping(t.Context(), newer))
	var state, phase, code string
	require.NoError(f.Store.DB().QueryRowContext(t.Context(), f.Store.Rebind(`
		SELECT retention_state FROM beeper_media_occurrences
		WHERE destination_key = ? AND revision = ?`), old.DestinationKey, old.Revision).Scan(&state))
	require.NoError(f.Store.DB().QueryRowContext(t.Context(), f.Store.Rebind(`
		SELECT phase, error_code FROM beeper_media_deliveries
		WHERE destination_key = ? AND processing_key = ?`), old.DestinationKey, old.ProcessingKey).Scan(&phase, &code))
	assert.Equal("revoked", state)
	assert.Equal("blocked", phase)
	assert.Equal("no_live_occurrence", code)

	require.NoError(repo.ReconcileBeeperMediaMapping(t.Context(), old))
	require.NoError(f.Store.DB().QueryRowContext(t.Context(), f.Store.Rebind(`
		SELECT phase, error_code FROM beeper_media_deliveries
		WHERE destination_key = ? AND processing_key = ?`), old.DestinationKey, old.ProcessingKey).Scan(&phase, &code))
	assert.Equal("pending-process", phase)
	assert.Empty(code)

	bulk := mediafixture.AddBeeperAudio(t, f.Store, f.Source.ID, f.ConvID, "bulk", strings.Repeat("b", 64))
	bulkMapping := bulk.Mapping("revocation-bulk", "r1", "bulk-key")
	mediafixture.RetainAudio(t, f.Store, bulkMapping, "bulk-occurrence")
	_, err = f.Store.DB().ExecContext(t.Context(), f.Store.Rebind(`
		UPDATE beeper_media_deliveries
		SET phase = 'pending-artifact', next_action_at = CURRENT_TIMESTAMP
		WHERE destination_key = ? AND processing_key = ?`), bulkMapping.DestinationKey, bulkMapping.ProcessingKey)
	require.NoError(err)
	require.NoError(f.Store.MarkMessageDeleted(f.Source.ID, bulk.SourceMessageID))
	require.NoError(repo.RevokeStaleBeeperMediaMappings(t.Context(), bulkMapping.DestinationKey))
	require.NoError(f.Store.DB().QueryRowContext(t.Context(), f.Store.Rebind(`
		SELECT phase, error_code FROM beeper_media_deliveries
		WHERE destination_key = ? AND processing_key = ?`), bulkMapping.DestinationKey, bulkMapping.ProcessingKey).Scan(&phase, &code))
	assert.Equal("blocked", phase)
	assert.Equal("no_live_occurrence", code)
	require.NoError(f.Store.ClearMessageDeletedFromSource(f.Source.ID, bulk.SourceMessageID))
	require.NoError(repo.ReconcileBeeperMediaMapping(t.Context(), bulkMapping))
	require.NoError(f.Store.DB().QueryRowContext(t.Context(), f.Store.Rebind(`
		SELECT phase, error_code FROM beeper_media_deliveries
		WHERE destination_key = ? AND processing_key = ?`), bulkMapping.DestinationKey, bulkMapping.ProcessingKey).Scan(&phase, &code))
	assert.Equal("pending-artifact", phase)
	assert.Empty(code)

	// The full sweep revokes pending and source-unavailable suppliers together.
	// The shared delivery waits until the last supplier disappears.
	pendingAudio := mediafixture.AddBeeperAudio(t, f.Store, f.Source.ID, f.ConvID, "sweep-pending", strings.Repeat("e", 64))
	sourceAudio := mediafixture.AddBeeperAudio(t, f.Store, f.Source.ID, f.ConvID, "sweep-source", strings.Repeat("e", 64))
	pendingMapping := pendingAudio.Mapping("revocation-sweep", "r1", "sweep-key")
	sourceMapping := sourceAudio.Mapping("revocation-sweep", "r1", "sweep-key")
	for _, mapping := range []mediadelivery.Mapping{pendingMapping, sourceMapping} {
		require.NoError(repo.ReconcileBeeperMediaMapping(t.Context(), mapping))
	}
	prepared, err := docbank.New(f.Store).PrepareBeeperMediaOperation(t.Context(), mediafixture.RetainOperation(sourceMapping))
	require.NoError(err)
	applied, err := docbank.New(f.Store).FinishBeeperMediaOperation(t.Context(), prepared, mediadelivery.Result{
		ErrorCode: "source_unavailable", SourceUnavailable: true})
	require.NoError(err)
	require.True(applied)
	require.NoError(f.Store.MarkMessageDeleted(f.Source.ID, pendingAudio.SourceMessageID))
	require.NoError(f.Store.MarkMessageDeleted(f.Source.ID, sourceAudio.SourceMessageID))
	require.NoError(docbank.New(f.Store).RevokeStaleBeeperMediaMappings(t.Context(), pendingMapping.DestinationKey))
	var pendingState, sourceState string
	require.NoError(f.Store.DB().QueryRowContext(t.Context(), f.Store.Rebind(`
		SELECT retention_state FROM beeper_media_occurrences
		WHERE destination_key = ? AND source_message_id = ?`), pendingMapping.DestinationKey,
		pendingMapping.SourceMessageID).Scan(&pendingState))
	require.NoError(f.Store.DB().QueryRowContext(t.Context(), f.Store.Rebind(`
		SELECT retention_state FROM beeper_media_occurrences
		WHERE destination_key = ? AND source_message_id = ?`), sourceMapping.DestinationKey,
		sourceMapping.SourceMessageID).Scan(&sourceState))
	assert.Equal("revoked", pendingState)
	assert.Equal("revoked", sourceState)
	require.NoError(f.Store.DB().QueryRowContext(t.Context(), f.Store.Rebind(`
		SELECT phase, error_code FROM beeper_media_deliveries
		WHERE destination_key = ? AND processing_key = ?`), pendingMapping.DestinationKey,
		pendingMapping.ProcessingKey).Scan(&phase, &code))
	assert.Equal("blocked", phase)
	assert.Equal("no_live_occurrence", code)

	gapAudio := mediafixture.AddBeeperAudio(t, f.Store, f.Source.ID, f.ConvID, "gap-revision", strings.Repeat("d", 64))
	retainedGap := gapAudio.Mapping("revocation-gap", "r1", "gap-key")
	mediafixture.RetainAudio(t, f.Store, retainedGap, "gap-occurrence")
	gapMapping := retainedGap
	gapMapping.Revision = "r-gap"
	gapMapping.RetentionOperationID = ""
	gapMapping.RetentionState = mediadelivery.RetentionBlocked
	gapMapping.ErrorCode = "source_raw_invalid"
	gapMapping.NextActionAt = time.Time{}
	require.NoError(docbank.New(f.Store).ReconcileBeeperMediaMapping(t.Context(), gapMapping))
	require.NoError(f.Store.DB().QueryRowContext(t.Context(), f.Store.Rebind(`
		SELECT phase, error_code FROM beeper_media_deliveries
		WHERE destination_key = ? AND processing_key = ?`), gapMapping.DestinationKey, gapMapping.ProcessingKey).Scan(&phase, &code))
	assert.Equal("blocked", phase)
	assert.Equal("source_raw_invalid", code)
	var receiptSourceID, receiptOccurrenceID string
	require.NoError(f.Store.DB().QueryRowContext(t.Context(), f.Store.Rebind(`
		SELECT retention_state, source_id, occurrence_id FROM beeper_media_occurrences
		WHERE destination_key = ? AND occurrence_ref = ? AND revision = ?`), retainedGap.DestinationKey,
		retainedGap.OccurrenceRef, retainedGap.Revision).Scan(&state, &receiptSourceID, &receiptOccurrenceID))
	assert.Equal("revoked", state)
	assert.Equal("source-"+retainedGap.SourceSHA256[:4], receiptSourceID)
	assert.Equal("gap-occurrence", receiptOccurrenceID)
	require.NoError(docbank.New(f.Store).ReconcileBeeperMediaMapping(t.Context(), retainedGap))
	require.NoError(f.Store.DB().QueryRowContext(t.Context(), f.Store.Rebind(`
		SELECT phase, error_code FROM beeper_media_deliveries
		WHERE destination_key = ? AND processing_key = ?`), gapMapping.DestinationKey, gapMapping.ProcessingKey).Scan(&phase, &code))
	assert.Equal("pending-artifact", phase)
	assert.Empty(code)

	observing := mediafixture.AddBeeperAudio(t, f.Store, f.Source.ID, f.ConvID, "observing", strings.Repeat("c", 64))
	observingMapping := observing.Mapping("revocation-observing", "r1", "observing-key")
	mediafixture.RetainAudio(t, f.Store, observingMapping, "observing-occurrence")
	dueAt := time.Now().UTC().Add(-time.Minute)
	_, err = f.Store.DB().ExecContext(t.Context(), f.Store.Rebind(`
		UPDATE beeper_media_deliveries
		SET phase = 'observing', processing_operation_id = '11111111-1111-4111-8111-111111111111',
		    source_id = 'source-cccc', source_version_id = 'version',
		    content_version_id = 'content', donor_occurrence_id = 'observing-occurrence',
		    job_id = 'job-c', operation_state = 'queued', coverage_state = 'pending',
		    next_action_at = ?
		WHERE destination_key = ? AND processing_key = ?`), dueAt, observingMapping.DestinationKey, observingMapping.ProcessingKey)
	require.NoError(err)
	require.NoError(f.Store.MarkMessageDeleted(f.Source.ID, observing.SourceMessageID))
	operation, ok, err := docbank.New(f.Store).NextBeeperMediaOperation(t.Context(), observingMapping.DestinationKey, time.Now().UTC())
	require.NoError(err)
	require.True(ok)
	assert.Equal(mediadelivery.OperationStatus, operation.Kind)
	assert.Equal("source-cccc", operation.DocbankSourceID)
	assert.Equal("job-c", operation.JobID)
}

func TestBeeperMediaUnchangedReconciliationDoesNotWrite(t *testing.T) {
	requireOuter := require.New(t)
	path := filepath.Join(t.TempDir(), "archive.db")
	st, err := store.Open(path)
	requireOuter.NoError(err)
	t.Cleanup(func() { requireOuter.NoError(st.Close()) })
	requireOuter.NoError(st.InitSchema())
	source, err := st.GetOrCreateSource("beeper", "signal")
	requireOuter.NoError(err)
	conversation, err := st.EnsureConversation(t.Context(), source.ID, "default-thread", "Thread")
	requireOuter.NoError(err)
	readOnly, err := store.OpenReadOnly(path)
	requireOuter.NoError(err)
	t.Cleanup(func() { requireOuter.NoError(readOnly.Close()) })

	for _, state := range []string{"pending", "retained", "blocked"} {
		t.Run(state, func(t *testing.T) {
			require := require.New(t)
			audio := mediafixture.AddBeeperAudio(t, st, source.ID, conversation, state, strings.Repeat("a", 64))
			mapping := audio.Mapping("unchanged", "r1", "shared-key")
			if state == "blocked" {
				mapping.RetentionState, mapping.ErrorCode = mediadelivery.RetentionBlocked, "source_raw_invalid"
			}
			if state == "retained" {
				mediafixture.RetainAudio(t, st, mapping, "retained-occurrence")
			} else {
				require.NoError(docbank.New(st).ReconcileBeeperMediaMapping(t.Context(), mapping))
			}
			require.NoError(docbank.New(readOnly).ReconcileBeeperMediaMapping(t.Context(), mapping))
		})
	}
}

func TestBeeperMediaLiveMappings(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	f := mediafixture.NewBeeperMedia(t)
	repo := docbank.New(f.Store)
	hash := strings.Repeat("d", 64)
	first := mediafixture.AddBeeperAudio(t, f.Store, f.Source.ID, f.ConvID, "m1", hash)
	second := mediafixture.AddBeeperAudio(t, f.Store, f.Source.ID, f.ConvID, "m2", hash)
	firstMapping, secondMapping := first.Mapping("live", "r1", ""), second.Mapping("live", "r1", "")
	mediafixture.RetainAudio(t, f.Store, firstMapping, "occurrence-1")
	mediafixture.RetainAudio(t, f.Store, secondMapping, "occurrence-2")
	assert.Equal([]string{"m1=occurrence-1", "m2=occurrence-2"}, liveMessageIDs(t, f.Store))

	_, err := f.Store.MergeDuplicates(t.Context(), second.MessageID, []int64{first.MessageID}, "batch-hide")
	require.NoError(err)
	assert.Equal([]string{"m2=occurrence-2"}, liveMessageIDs(t, f.Store))
	_, err = f.Store.UndoDedup(t.Context(), "batch-hide")
	require.NoError(err)
	require.NoError(repo.ReconcileBeeperMediaMapping(t.Context(), firstMapping))
	assert.Equal([]string{"m1=occurrence-1", "m2=occurrence-2"}, liveMessageIDs(t, f.Store))

	require.NoError(f.Store.MarkMessageDeleted(f.Source.ID, "m1"))
	assert.Equal([]string{"m2=occurrence-2"}, liveMessageIDs(t, f.Store))
	require.NoError(f.Store.ClearMessageDeletedFromSource(f.Source.ID, "m1"))
	require.NoError(repo.ReconcileBeeperMediaMapping(t.Context(), firstMapping))
	assert.Equal([]string{"m1=occurrence-1", "m2=occurrence-2"}, liveMessageIDs(t, f.Store))

	// Same-key byte replacement withdraws only the replaced occurrence.
	_, err = f.Store.DB().ExecContext(t.Context(), f.Store.Rebind(`UPDATE attachments SET content_hash = ? WHERE id = ?`),
		strings.Repeat("e", 64), second.AttachmentID)
	require.NoError(err)
	assert.Equal([]string{"m1=occurrence-1"}, liveMessageIDs(t, f.Store))

	// A reaction-only update does not withdraw an unchanged audio occurrence.
	require.NoError(f.Store.UpsertMessageRawWithFormat(first.MessageID,
		[]byte(`{"id":"m1","reactions":[{"reactionKey":"👍"}],"attachments":[{"id":"mxc://audio/m1"}]}`), "beeper_json"))
	assert.Equal([]string{"m1=occurrence-1"}, liveMessageIDs(t, f.Store))

	// Hard deletion removes the last live occurrence.
	_, err = f.Store.MergeDuplicates(t.Context(), second.MessageID, []int64{first.MessageID}, "batch-delete")
	require.NoError(err)
	_, err = f.Store.DeleteDedupedBatch("batch-delete")
	require.NoError(err)
	assert.Empty(liveMessageIDs(t, f.Store))
	var revoked int
	require.NoError(f.Store.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM beeper_media_occurrences WHERE retention_state = 'revoked'`).Scan(&revoked))
	assert.Equal(2, revoked)
}

func TestBeeperMediaDiscovery(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	f := mediafixture.NewBeeperMedia(t)
	repo := docbank.New(f.Store)
	initial, err := repo.LoadBeeperMediaScan(t.Context(), "missing")
	require.NoError(err)
	assert.Equal(mediadelivery.Scan{DestinationKey: "missing"}, initial)
	var checkpoints int
	require.NoError(f.Store.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM archive_metadata WHERE key = 'beeper_media_scan:missing'`).Scan(&checkpoints))
	assert.Zero(checkpoints, "the first audio checkpoint load writes nothing")
	var audios []mediafixture.BeeperAudio
	for i := range 3 {
		audios = append(audios, mediafixture.AddBeeperAudio(t, f.Store, f.Source.ID, f.ConvID,
			fmt.Sprintf("m%03d", i), fmt.Sprintf("%064x", i+1)))
	}
	gmail, err := f.Store.GetOrCreateSource("gmail", "other@example.com")
	require.NoError(err)
	gmailConversation, err := f.Store.EnsureConversation(t.Context(), gmail.ID, "gmail-thread", "Thread")
	require.NoError(err)
	mediafixture.AddBeeperAudio(t, f.Store, gmail.ID, gmailConversation, "gmail-audio", strings.Repeat("f", 64))
	_, err = f.Store.MergeDuplicates(t.Context(), audios[1].MessageID, []int64{audios[0].MessageID}, "hidden")
	require.NoError(err)

	page, err := repo.ListBeeperMediaCandidates(t.Context(), 0, 2)
	require.NoError(err)
	require.Len(page, 2)
	assert.Equal(audios[1].AttachmentID, page[0].AttachmentID)
	rest, err := repo.ListBeeperMediaCandidates(t.Context(), page[1].AttachmentID, 2)
	require.NoError(err)
	require.Len(rest, 1)
	assert.Equal("gmail", rest[0].SourceType)
	assert.Equal("gmail-audio", rest[0].SourceMessageID)
	_, err = repo.ListBeeperMediaCandidates(t.Context(), 0, 1001)
	require.Error(err)

	scan, err := repo.LoadBeeperMediaScan(t.Context(), "discovery")
	require.NoError(err)
	advanced := scan
	advanced.AfterAttachmentID, advanced.PassHighWater = page[1].AttachmentID, 200
	swapped, err := repo.AdvanceBeeperMediaScan(t.Context(), "discovery", scan, advanced)
	require.NoError(err)
	assert.True(swapped)
	swapped, err = repo.AdvanceBeeperMediaScan(t.Context(), "discovery", scan, mediadelivery.Scan{DestinationKey: "discovery"})
	require.NoError(err)
	assert.False(swapped)
	loaded, err := repo.LoadBeeperMediaScan(t.Context(), "discovery")
	require.NoError(err)
	assert.Equal(advanced, loaded)

	// A failing item moves behind its peers instead of starving them.
	poison, healthy := audios[1].Mapping("discovery", "r", ""), audios[2].Mapping("discovery", "r", "")
	require.NoError(repo.ReconcileBeeperMediaMapping(t.Context(), poison))
	require.NoError(repo.ReconcileBeeperMediaMapping(t.Context(), healthy))
	next, ok, err := repo.NextBeeperMediaOperation(t.Context(), "discovery", time.Now().UTC())
	require.NoError(err)
	require.True(ok)
	assert.Equal(poison.OccurrenceRef, next.OccurrenceRef)
	applied, err := repo.FinishBeeperMediaOperation(t.Context(), next, mediadelivery.Result{ErrorCode: "server_error", Retry: true})
	require.NoError(err)
	require.True(applied)
	next, ok, err = repo.NextBeeperMediaOperation(t.Context(), "discovery", time.Now().UTC())
	require.NoError(err)
	require.True(ok)
	assert.Equal(healthy.OccurrenceRef, next.OccurrenceRef)

	// Registration can be abandoned and repeated; the journal replays only
	// after a completed reconciliation and advances after local commits.
	consumer, created, err := f.Store.RegisterAttachmentChangeConsumer(t.Context(), docbank.BeeperMediaAttachmentConsumerKey)
	require.NoError(err)
	require.True(created)
	require.NoError(f.Store.UnregisterAttachmentChangeConsumer(t.Context(), docbank.BeeperMediaAttachmentConsumerKey))
	again, created, err := f.Store.RegisterAttachmentChangeConsumer(t.Context(), docbank.BeeperMediaAttachmentConsumerKey)
	require.NoError(err)
	require.True(created)
	assert.GreaterOrEqual(again.BaselineSequence, consumer.BaselineSequence)
	_, err = f.Store.ListAttachmentChanges(t.Context(), docbank.BeeperMediaAttachmentConsumerKey, 100)
	require.Error(err)
	require.NoError(f.Store.CompleteAttachmentChangeReconciliation(t.Context(), docbank.BeeperMediaAttachmentConsumerKey, again.BaselineSequence))
	late := mediafixture.AddBeeperAudio(t, f.Store, f.Source.ID, f.ConvID, "late", strings.Repeat("9", 64))
	changes, err := f.Store.ListAttachmentChanges(t.Context(), docbank.BeeperMediaAttachmentConsumerKey, 100)
	require.NoError(err)
	require.NotEmpty(changes)
	require.NoError(repo.ReconcileBeeperMediaMapping(t.Context(), late.Mapping("discovery", "r", "")))
	require.NoError(f.Store.AdvanceAttachmentChangeConsumer(t.Context(), docbank.BeeperMediaAttachmentConsumerKey, changes[len(changes)-1].Sequence))
	changes, err = f.Store.ListAttachmentChanges(t.Context(), docbank.BeeperMediaAttachmentConsumerKey, 100)
	require.NoError(err)
	assert.Empty(changes)
}

func TestBeeperMediaCandidateAttachmentStates(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	f := mediafixture.NewBeeperMedia(t)
	gmail, err := f.Store.GetOrCreateSource("gmail", "rod@example.com")
	require.NoError(err)
	gmailConversation, err := f.Store.EnsureConversation(t.Context(), gmail.ID, "gmail-thread", "Thread")
	require.NoError(err)
	states := []string{"", "stored", "pending", "failed", "skipped"}
	want := make(map[int64]string)
	for i, state := range states {
		audio := mediafixture.AddBeeperAudio(t, f.Store, gmail.ID, gmailConversation,
			fmt.Sprintf("gmail-%s-%d", state, i), fmt.Sprintf("%064x", i+1))
		if state == "" {
			_, err = f.Store.DB().ExecContext(t.Context(), f.Store.Rebind(`UPDATE attachments SET attachment_state = NULL WHERE id = ?`), audio.AttachmentID)
		} else {
			_, err = f.Store.DB().ExecContext(t.Context(), f.Store.Rebind(`UPDATE attachments SET attachment_state = ? WHERE id = ?`),
				state, audio.AttachmentID)
		}
		require.NoError(err)
		if state == "" || state == "stored" {
			want[audio.AttachmentID] = state
		}
	}
	zeroBytes := mediafixture.AddBeeperAudio(t, f.Store, gmail.ID, gmailConversation, "gmail-zero-bytes", fmt.Sprintf("%064x", 9))
	_, err = f.Store.DB().ExecContext(t.Context(), f.Store.Rebind(`UPDATE attachments SET size = 0 WHERE id = ?`), zeroBytes.AttachmentID)
	require.NoError(err)
	// Legacy Beeper audio has a NULL state; only rows with archived bytes count.
	legacyStored := mediafixture.AddBeeperAudio(t, f.Store, f.Source.ID, f.ConvID, "beeper-legacy-stored", strings.Repeat("a", 64))
	_, err = f.Store.DB().ExecContext(t.Context(), f.Store.Rebind(`UPDATE attachments SET attachment_state = NULL WHERE id = ?`), legacyStored.AttachmentID)
	require.NoError(err)
	want[legacyStored.AttachmentID] = ""
	legacyMissing := mediafixture.AddBeeperAudio(t, f.Store, f.Source.ID, f.ConvID, "beeper-legacy-missing", strings.Repeat("c", 64))
	_, err = f.Store.DB().ExecContext(t.Context(), f.Store.Rebind(`UPDATE attachments SET attachment_state = NULL, storage_path = '' WHERE id = ?`),
		legacyMissing.AttachmentID)
	require.NoError(err)

	candidates, err := docbank.New(f.Store).ListBeeperMediaCandidates(t.Context(), 0, 10)
	require.NoError(err)
	require.Len(candidates, len(want))
	for _, candidate := range candidates {
		assert.Equal(want[candidate.AttachmentID], candidate.AttachmentState)
		delete(want, candidate.AttachmentID)
	}
	assert.Empty(want)
}

func TestBeeperMediaMergeSkipsPreservedAudioWithOldProviderReference(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	f := mediafixture.NewBeeperMedia(t)
	repo := docbank.New(f.Store)

	conversationIdentity := "!merge:beeper.local"
	historicalConversation, err := f.Store.EnsureConversation(t.Context(), f.Source.ID, conversationIdentity, "Thread")
	require.NoError(err)
	destination, err := f.Store.GetOrCreateSource("beeper", "signal-main")
	require.NoError(err)
	destinationConversation, err := f.Store.EnsureConversation(t.Context(), destination.ID, conversationIdentity, "Thread")
	require.NoError(err)

	hash := strings.Repeat("a", 64)
	historical := mediafixture.AddBeeperAudio(t, f.Store, f.Source.ID, historicalConversation, "history-audio", hash)
	live := mediafixture.AddBeeperAudio(t, f.Store, destination.ID, destinationConversation, "live-audio", hash)
	senderID, err := f.Store.EnsureParticipant("sender@example.test", "Example Sender", "example.test")
	require.NoError(err)
	sentAt := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	_, err = f.Store.DB().ExecContext(t.Context(), f.Store.Rebind(`
		UPDATE messages SET sender_id = ?, sent_at = ? WHERE id IN (?, ?)
	`), senderID, sentAt, historical.MessageID, live.MessageID)
	require.NoError(err)

	// Preserve the old filename while the live occurrence keeps its own name.
	_, err = f.Store.DB().ExecContext(t.Context(), f.Store.Rebind(`UPDATE attachments SET filename = 'historical-audio.ogg' WHERE id = ?`), historical.AttachmentID)
	require.NoError(err)
	merged, err := f.Store.MergeSourcesContext(t.Context(), store.MergeSourcesRequest{
		FromSourceID: f.Source.ID, IntoSourceID: destination.ID,
	})
	require.NoError(err)
	assert.Equal(int64(1), merged.DuplicatesHidden)

	var copiedID int64
	var copiedPartKey string
	var copiedProviderAttachmentID string
	require.NoError(f.Store.DB().QueryRowContext(t.Context(), f.Store.Rebind(`
		SELECT attachment.id, attachment.source_part_key, attachment.source_attachment_id
		FROM attachments attachment
		JOIN source_merge_preserved_attachments marker ON marker.attachment_id = attachment.id
		WHERE attachment.message_id = ?
	`), live.MessageID).Scan(&copiedID, &copiedPartKey, &copiedProviderAttachmentID))
	assert.Contains(copiedProviderAttachmentID, "history-audio")
	assert.Contains(copiedPartKey, "msgvault-archive:")

	candidates, err := repo.ListBeeperMediaCandidates(t.Context(), 0, 10)
	require.NoError(err)
	require.Len(candidates, 1, "the survivor's provider reference is the only current audio candidate")
	assert.Equal(live.AttachmentID, candidates[0].AttachmentID)
	assert.Equal("beeper:mxc://audio/live-audio", candidates[0].SourceAttachmentID)

	stale := live.Mapping("preserved-copy", "revision", "")
	stale.SourceIdentifier = destination.Identifier
	stale.SourceConversationID = conversationIdentity
	stale.OccurrenceRef = "msgvault:preserved-copy"
	stale.SourceAttachmentID = copiedProviderAttachmentID
	stale.SourcePartKey = copiedPartKey
	stale.AttachmentID = copiedID
	require.NoError(repo.ReconcileBeeperMediaMapping(t.Context(), stale))
	require.NoError(repo.RevokeStaleBeeperMediaMappings(t.Context(), stale.DestinationKey))
	var state, errorCode string
	require.NoError(f.Store.DB().QueryRowContext(t.Context(), f.Store.Rebind(`
		SELECT retention_state, error_code FROM beeper_media_occurrences
		WHERE destination_key = ? AND occurrence_ref = ? AND revision = ?
	`), stale.DestinationKey, stale.OccurrenceRef, stale.Revision).Scan(&state, &errorCode))
	assert.Equal(mediadelivery.RetentionRevoked, state)
	assert.Equal("no_live_occurrence", errorCode)
}

func TestBeeperMediaSchemaReopen(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	path := filepath.Join(t.TempDir(), "archive.db")
	open := func() *store.Store {
		st, err := store.Open(path)
		require.NoError(err)
		require.NoError(st.InitSchema())
		return st
	}

	st := open()
	source, err := st.GetOrCreateSource("beeper", "signal")
	require.NoError(err)
	conversation, err := st.EnsureConversation(t.Context(), source.ID, "default-thread", "Thread")
	require.NoError(err)
	audio := mediafixture.AddBeeperAudio(t, st, source.ID, conversation, "message-1", strings.Repeat("a", 64))
	_, err = st.DB().ExecContext(t.Context(), `DROP TABLE beeper_media_deliveries`)
	require.NoError(err)
	_, err = st.DB().ExecContext(t.Context(), `DROP TABLE beeper_media_occurrences`)
	require.NoError(err)
	require.NoError(st.Close())

	// An archive written before this route opens with the new tables.
	st = open()
	var messages int
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM messages`).Scan(&messages))
	assert.Equal(1, messages)
	mapping := audio.Mapping("destination", "revision", "processing")
	require.NoError(docbank.New(st).ReconcileBeeperMediaMapping(t.Context(), mapping))
	pending, ok, err := docbank.New(st).NextBeeperMediaOperation(t.Context(), "destination", time.Now().UTC())
	require.NoError(err)
	require.True(ok)

	invalid := mapping
	invalid.OccurrenceRef, invalid.SourceSHA256 = "msgvault:invalid", "not-a-digest"
	require.Error(docbank.New(st).ReconcileBeeperMediaMapping(t.Context(), invalid))
	_, err = st.DB().ExecContext(t.Context(), `INSERT INTO beeper_media_occurrences
		(destination_key, occurrence_ref, revision, source_type, source_identifier, source_conversation_id,
		 source_message_id, source_attachment_id, source_part_key, source_sha256, byte_length,
		 occurrence_json, request_filename, request_mime_type)
		VALUES ('destination', 'msgvault:message-1', 'revision', 'beeper', 'signal', 'c', 'm', 'a', 'p',
		        'x', 1, '{}', 'f', 'audio/wav')`)
	require.Error(err)
	require.NoError(st.Close())

	st = open()
	defer func() { require.NoError(st.Close()) }()
	replayed, ok, err := docbank.New(st).NextBeeperMediaOperation(t.Context(), "destination", time.Now().UTC())
	require.NoError(err)
	require.True(ok)
	assert.Equal(pending.OperationID, replayed.OperationID)
	var occurrences, deliveries int
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM beeper_media_occurrences`).Scan(&occurrences))
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM beeper_media_deliveries`).Scan(&deliveries))
	assert.Equal(1, occurrences)
	assert.Equal(1, deliveries)
}

func TestMessageMediaOccurrences(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	f := mediafixture.NewBeeperMedia(t)
	repo := docbank.New(f.Store)
	ctx := t.Context()
	list := func(messageID int64) []docbank.MessageMediaOccurrence {
		t.Helper()
		occurrences, err := repo.ListMessageMediaOccurrences(ctx, "reader", messageID)
		require.NoError(err)
		return occurrences
	}
	retentionState := func(audio mediafixture.BeeperAudio) string {
		t.Helper()
		var state string
		require.NoError(f.Store.DB().QueryRowContext(t.Context(), f.Store.Rebind(`SELECT retention_state FROM beeper_media_occurrences
			WHERE destination_key = 'reader' AND occurrence_ref = ?`), "msgvault:"+audio.SourceMessageID).Scan(&state))
		return state
	}

	retained := mediafixture.AddBeeperAudio(t, f.Store, f.Source.ID, f.ConvID, "retained", strings.Repeat("1", 64))
	mediafixture.RetainAudio(t, f.Store, retained.Mapping("reader", "r1", "key"), "occurrence-1")
	occurrences := list(retained.MessageID)
	require.Len(occurrences, 1)
	assert.Equal(docbank.MessageMediaOccurrence{
		MessageID: retained.MessageID, ConversationID: f.ConvID,
		ContainingTitle: "Default Thread",
		AttachmentID:    retained.AttachmentID, Filename: "voice.wav", Size: 44, AttachmentState: attachmentpolicy.StateStored,
		OccurrenceRef: "msgvault:retained", Revision: "r1", RetentionState: mediadelivery.RetentionRetained,
		VaultUID: "vault", DocbankSourceID: "source-1111", SourceVersionID: "version",
		ContentVersionID: "content", DeliveryProfile: "supplied-transcript", DeliveryPhase: "pending-artifact", BytesArchived: true,
	}, occurrences[0])
	date := time.Date(2026, time.July, 18, 12, 0, 0, 0, time.UTC)
	_, err := f.Store.DB().ExecContext(t.Context(), f.Store.Rebind(`UPDATE messages SET subject = ?, sent_at = ? WHERE id = ?`), "Quarterly review", date, retained.MessageID)
	require.NoError(err)
	occurrences = list(retained.MessageID)
	assert.Equal("Quarterly review", occurrences[0].ContainingTitle)
	require.NotNil(occurrences[0].OccurredAt)
	assert.True(date.Equal(*occurrences[0].OccurredAt))
	_, err = f.Store.DB().ExecContext(t.Context(), f.Store.Rebind(`UPDATE messages SET subject = '', sent_at = NULL WHERE id = ?`), retained.MessageID)
	require.NoError(err)
	_, err = f.Store.DB().ExecContext(t.Context(), f.Store.Rebind(`UPDATE conversations SET title = '' WHERE id = ?`), f.ConvID)
	require.NoError(err)
	occurrences = list(retained.MessageID)
	assert.Empty(occurrences[0].ContainingTitle)
	assert.Nil(occurrences[0].OccurredAt)
	internalDate := date.Add(-time.Hour)
	_, err = f.Store.DB().ExecContext(t.Context(), f.Store.Rebind(`UPDATE messages SET sent_at = NULL, received_at = ?, internal_date = ? WHERE id = ?`), date, internalDate, retained.MessageID)
	require.NoError(err)
	occurrences = list(retained.MessageID)
	require.NotNil(occurrences[0].OccurredAt)
	assert.True(date.Equal(*occurrences[0].OccurredAt))
	_, err = f.Store.DB().ExecContext(t.Context(), f.Store.Rebind(`UPDATE messages SET received_at = NULL WHERE id = ?`), retained.MessageID)
	require.NoError(err)
	occurrences = list(retained.MessageID)
	require.NotNil(occurrences[0].OccurredAt)
	assert.True(internalDate.Equal(*occurrences[0].OccurredAt))
	_, err = f.Store.DB().ExecContext(t.Context(), f.Store.Rebind(`UPDATE beeper_media_deliveries SET phase = 'done',
		operation_state = 'succeeded', supplied_input_id = 'input-key' WHERE destination_key = 'reader' AND processing_key = 'key'`))
	require.NoError(err)
	occurrences = list(retained.MessageID)
	require.Len(occurrences, 1)
	assert.Equal("done", occurrences[0].DeliveryPhase)
	assert.Equal("succeeded", occurrences[0].DeliveryOperationState)
	assert.Equal("input-key", occurrences[0].SuppliedInputID)
	awaiting := []docbank.MessageMediaOccurrence{{
		AttachmentID: retained.AttachmentID, Filename: "voice.wav", Size: 44, BytesArchived: true, AttachmentState: attachmentpolicy.StateStored,
	}}
	other, err := repo.ListMessageMediaOccurrences(ctx, "other-destination", retained.MessageID)
	require.NoError(err)
	assert.Equal(awaiting, other, "another destination has not discovered it")

	pending := mediafixture.AddBeeperAudio(t, f.Store, f.Source.ID, f.ConvID, "pending", strings.Repeat("2", 64))
	require.NoError(repo.ReconcileBeeperMediaMapping(ctx, pending.Mapping("reader", "r1", "")))
	occurrences = list(pending.MessageID)
	require.Len(occurrences, 1)
	assert.Equal(mediadelivery.RetentionPending, occurrences[0].RetentionState)
	assert.Empty(occurrences[0].DocbankSourceID)

	revoked := mediafixture.AddBeeperAudio(t, f.Store, f.Source.ID, f.ConvID, "revoked", strings.Repeat("3", 64))
	revokedMapping := revoked.Mapping("reader", "r1", "")
	require.NoError(repo.ReconcileBeeperMediaMapping(ctx, revokedMapping))
	prepared, err := repo.PrepareBeeperMediaOperation(ctx, mediafixture.RetainOperation(revokedMapping))
	require.NoError(err)
	applied, err := repo.FinishBeeperMediaOperation(ctx, prepared,
		mediadelivery.Result{ErrorCode: "no_live_occurrence", Revoked: true})
	require.NoError(err)
	require.True(applied)
	listed := list(revoked.MessageID)
	require.Len(listed, 1)
	assert.True(listed[0].BytesArchived, "live audio with only a revoked mapping stays captured")
	assert.Empty(listed[0].OccurrenceRef)

	// Reading never revokes: the worker owns that transition.
	deleted := mediafixture.AddBeeperAudio(t, f.Store, f.Source.ID, f.ConvID, "deleted", strings.Repeat("4", 64))
	mediafixture.RetainAudio(t, f.Store, deleted.Mapping("reader", "r1", ""), "occurrence-4")
	require.NoError(f.Store.MarkMessageDeleted(f.Source.ID, deleted.SourceMessageID))
	assert.Empty(list(deleted.MessageID))
	assert.Equal(mediadelivery.RetentionRetained, retentionState(deleted))

	hidden := mediafixture.AddBeeperAudio(t, f.Store, f.Source.ID, f.ConvID, "hidden", strings.Repeat("5", 64))
	mediafixture.RetainAudio(t, f.Store, hidden.Mapping("reader", "r1", ""), "occurrence-5")
	require.Len(list(hidden.MessageID), 1)
	_, err = f.Store.MergeDuplicates(t.Context(), retained.MessageID, []int64{hidden.MessageID}, "batch-hide")
	require.NoError(err)
	assert.Empty(list(hidden.MessageID))

	replaced := mediafixture.AddBeeperAudio(t, f.Store, f.Source.ID, f.ConvID, "replaced", strings.Repeat("6", 64))
	mediafixture.RetainAudio(t, f.Store, replaced.Mapping("reader", "r1", ""), "occurrence-6")
	_, err = f.Store.DB().ExecContext(t.Context(), f.Store.Rebind(`UPDATE attachments SET content_hash = ? WHERE id = ?`),
		strings.Repeat("7", 64), replaced.AttachmentID)
	require.NoError(err)
	listed = list(replaced.MessageID)
	require.Len(listed, 1)
	assert.True(listed[0].BytesArchived, "changed bytes remain captured without using the old occurrence")
	assert.Empty(listed[0].OccurrenceRef)

	// Discovery blocks an untyped oversized file as unsupported_media; only audio among
	// those is a recording. Audio blocked after retention began stays, whatever the code.
	gmail, err := f.Store.GetOrCreateSource("gmail", "other@example.com")
	require.NoError(err)
	gmailConversation, err := f.Store.EnsureConversation(t.Context(), gmail.ID, "gmail-thread", "Thread")
	require.NoError(err)
	for _, file := range []struct {
		name, mime, mediaType, code string
		discovered, hidden          bool
	}{
		{"clip.mp4", "video/mp4", "video", "unsupported_media", true, true},
		{"memo.mp3", "application/octet-stream", "", "unsupported_media", true, false},
		{"attachment.bin", "application/octet-stream", "", "credential_unavailable", false, false},
		{"header.bin", "application/octet-stream", "", "unsupported_media", false, false},
	} {
		video := mediafixture.AddBeeperAudio(t, f.Store, gmail.ID, gmailConversation, "gmail-"+file.name, mediafixture.DigestString(file.name))
		_, err = f.Store.DB().ExecContext(t.Context(), f.Store.Rebind(`UPDATE attachments SET filename = ?, mime_type = ?, media_type = ?
			WHERE id = ?`), file.name, file.mime, file.mediaType, video.AttachmentID)
		require.NoError(err)
		mapping := video.Mapping("reader", "r1", "")
		mapping.SourceType, mapping.SourceIdentifier, mapping.SourceConversationID = "gmail", "other@example.com", "gmail-thread"
		if file.discovered {
			mapping.RetentionState, mapping.ErrorCode = mediadelivery.RetentionBlocked, file.code
			require.NoError(repo.ReconcileBeeperMediaMapping(ctx, mapping))
		} else {
			require.NoError(repo.ReconcileBeeperMediaMapping(ctx, mapping))
			prepared, err := repo.PrepareBeeperMediaOperation(ctx, mediafixture.RetainOperation(mapping))
			require.NoError(err)
			applied, err := repo.FinishBeeperMediaOperation(ctx, prepared, mediadelivery.Result{ErrorCode: file.code})
			require.NoError(err)
			require.True(applied)
		}
		listed = list(video.MessageID)
		for _, destination := range []string{"", "other-destination"} {
			local, err := repo.ListMessageMediaOccurrences(ctx, destination, video.MessageID)
			require.NoError(err)
			if file.hidden {
				assert.Empty(local, file.name)
			} else {
				assert.Equal([]docbank.MessageMediaOccurrence{{AttachmentID: video.AttachmentID,
					Filename: file.name, Size: 44, BytesArchived: true, AttachmentState: attachmentpolicy.StateStored}}, local, file.name)
			}
		}
		if file.hidden {
			assert.Empty(listed, file.name)
			continue
		}
		require.Len(listed, 1, file.name)
		assert.Equal(mediadelivery.RetentionBlocked, listed[0].RetentionState, file.name)
		assert.Equal(file.code, listed[0].ErrorCode, file.name)
		if file.name == "attachment.bin" {
			mapping.DestinationKey = "duplicate-destination"
			require.NoError(repo.ReconcileBeeperMediaMapping(ctx, mapping))
			local, err := repo.ListMessageMediaOccurrences(ctx, "", video.MessageID)
			require.NoError(err)
			require.Len(local, 1, "multiple mappings classify one attachment")
			_, err = f.Store.MergeDuplicates(t.Context(), retained.MessageID, []int64{video.MessageID}, "hide-generic")
			require.NoError(err)
			local, err = repo.ListMessageMediaOccurrences(ctx, "", video.MessageID)
			require.NoError(err)
			assert.Empty(local)
		}
		if file.name == "header.bin" {
			_, err = f.Store.DB().ExecContext(t.Context(), f.Store.Rebind(`UPDATE attachments SET content_hash = ? WHERE id = ?`),
				mediafixture.DigestString("replacement"), video.AttachmentID)
			require.NoError(err)
			local, err := repo.ListMessageMediaOccurrences(ctx, "", video.MessageID)
			require.NoError(err)
			assert.Empty(local, "the old header classification does not follow replaced bytes")
			_, err = f.Store.DB().ExecContext(t.Context(), f.Store.Rebind(`UPDATE attachments SET content_hash = ? WHERE id = ?`),
				video.Hash, video.AttachmentID)
			require.NoError(err)
			require.NoError(f.Store.MarkMessageDeleted(gmail.ID, video.SourceMessageID))
			local, err = repo.ListMessageMediaOccurrences(ctx, "", video.MessageID)
			require.NoError(err)
			assert.Empty(local)
		}
	}

	// Archived audio remains visible even when the worker cannot type its format.
	for _, file := range []struct {
		name, mime string
	}{
		{"call.wav", "application/octet-stream"},
		{"call", "audio/mpeg"},
		{"note.ogg", "application/octet-stream"},
	} {
		audio := mediafixture.AddBeeperAudio(t, f.Store, gmail.ID, gmailConversation, "gmail-stored-"+file.name,
			mediafixture.DigestString("stored-"+file.name))
		_, err = f.Store.DB().ExecContext(t.Context(), f.Store.Rebind(`UPDATE attachments SET filename = ?, mime_type = ?, media_type = ''
			WHERE id = ?`), file.name, file.mime, audio.AttachmentID)
		require.NoError(err)
		listed = list(audio.MessageID)
		require.Len(listed, 1, file.name)
		assert.True(listed[0].BytesArchived, file.name)
		if file.name == "note.ogg" {
			_, err = f.Store.DB().ExecContext(t.Context(), f.Store.Rebind(`UPDATE attachments SET attachment_role = 'unknown' WHERE id = ?`), audio.AttachmentID)
			require.NoError(err)
			listed = list(audio.MessageID)
			require.Len(listed, 1)
			assert.True(listed[0].BytesArchived)
			_, err = f.Store.DB().ExecContext(t.Context(), f.Store.Rebind(`UPDATE sources SET identifier = '' WHERE id = ?`), gmail.ID)
			require.NoError(err)
			listed = list(audio.MessageID)
			require.Len(listed, 1)
			assert.True(listed[0].BytesArchived)
		}
	}

	// Older releases stored duplicate Slack and Discord bytes as hashless rows
	// pointing at a trusted CAS path. Those bytes are archived; a provider
	// placeholder path is not.
	slack, err := f.Store.GetOrCreateSource("slack", "T01:U01")
	require.NoError(err)
	slackConversation, err := f.Store.EnsureConversation(t.Context(), slack.ID, "slack-channel", "Channel")
	require.NoError(err)
	for _, alias := range []struct {
		sourceAttachmentID, state, placeholder string
		archived                               bool
	}{
		{"slack:F01", "", "", true},
		{"discord:A03", "", "", true},
		{"slack:F04", "", "slack:pending:F04", false},
		{"slack:F05", "", "none", false},
	} {
		audio := mediafixture.AddBeeperAudio(t, f.Store, slack.ID, slackConversation, "alias-"+alias.sourceAttachmentID,
			mediafixture.DigestString(alias.sourceAttachmentID))
		storagePath := alias.placeholder
		switch storagePath {
		case "":
			storagePath = audio.Hash[:2] + "/" + audio.Hash
		case "none":
			storagePath = ""
		}
		_, err = f.Store.DB().ExecContext(t.Context(), f.Store.Rebind(`UPDATE attachments
			SET content_hash = '', storage_path = ?, attachment_state = NULLIF(?, ''), source_attachment_id = ?,
			    filename = 'voice.ogg', mime_type = 'audio/ogg'
			WHERE id = ?`), storagePath, alias.state, alias.sourceAttachmentID, audio.AttachmentID)
		require.NoError(err)
		listed = list(audio.MessageID)
		require.Len(listed, 1, alias.sourceAttachmentID)
		assert.Equal(alias.archived, listed[0].BytesArchived, alias.sourceAttachmentID)
		assert.Empty(listed[0].OccurrenceRef, alias.sourceAttachmentID)
	}

	legacyMissing := mediafixture.AddBeeperAudio(t, f.Store, f.Source.ID, f.ConvID, "legacy-missing-reader", strings.Repeat("c", 64))
	_, err = f.Store.DB().ExecContext(t.Context(), f.Store.Rebind(`UPDATE attachments SET attachment_state = NULL, storage_path = '' WHERE id = ?`), legacyMissing.AttachmentID)
	require.NoError(err)
	listed = list(legacyMissing.MessageID)
	require.Len(listed, 1)
	assert.Equal(legacyMissing.AttachmentID, listed[0].AttachmentID)
	assert.Empty(listed[0].OccurrenceRef)

	// Audio that never reached the archive is listed without Docbank identity; other media is not.
	for _, write := range []store.AttachmentWrite{
		{Filename: "late.ogg", MIMEType: "audio/ogg", Size: 12, SourceAttachmentID: "beeper:late",
			SourcePartKey: "beeper:late", MediaType: "voice_note", State: attachmentpolicy.StateSkipped,
			SkipReason: attachmentpolicy.SkipSizeCap, Role: store.AttachmentRoleStandalone,
			RoleSource: store.AttachmentRoleSourceImporterSemantics},
		{Filename: "photo.jpg", MIMEType: "image/jpeg", Size: 30, SourceAttachmentID: "beeper:photo",
			SourcePartKey: "beeper:photo", MediaType: "image", State: attachmentpolicy.StateSkipped,
			SkipReason: attachmentpolicy.SkipSizeCap, Role: store.AttachmentRoleStandalone,
			RoleSource: store.AttachmentRoleSourceImporterSemantics},
		// Slack leaves media_type empty on files it never downloaded.
		{Filename: "clip.mp3", MIMEType: "audio/mpeg", Size: 20, SourceAttachmentID: "slack:clip",
			SourcePartKey: "slack:clip", State: attachmentpolicy.StateFailed,
			SkipReason: attachmentpolicy.SkipFetchFailure, Role: store.AttachmentRoleStandalone,
			RoleSource: store.AttachmentRoleSourceImporterSemantics},
		// Importers can leave voice notes with a generic type and only a name.
		{Filename: "note.OGG", MIMEType: "application/octet-stream", Size: 9, SourceAttachmentID: "beeper:note-ogg",
			SourcePartKey: "beeper:note-ogg", State: attachmentpolicy.StateFailed,
			SkipReason: attachmentpolicy.SkipFetchFailure, Role: store.AttachmentRoleStandalone,
			RoleSource: store.AttachmentRoleSourceImporterSemantics},
		{Filename: "memo.m4a", Size: 8, SourceAttachmentID: "beeper:memo-m4a",
			SourcePartKey: "beeper:memo-m4a", State: attachmentpolicy.StateFailed,
			SkipReason: attachmentpolicy.SkipFetchFailure, Role: store.AttachmentRoleStandalone,
			RoleSource: store.AttachmentRoleSourceImporterSemantics},
	} {
		require.NoError(f.Store.UpsertAttachmentRecord(ctx, retained.MessageID, write))
	}
	occurrences = list(retained.MessageID)
	require.Len(occurrences, 5)
	assert.Equal("msgvault:retained", occurrences[0].OccurrenceRef)
	assert.Equal(int64(12), occurrences[1].Size)
	assert.Equal(attachmentpolicy.StateSkipped, occurrences[1].AttachmentState)
	assert.False(occurrences[1].BytesArchived)
	assert.Empty(occurrences[1].RetentionState)
	assert.Empty(occurrences[1].DocbankSourceID)
	for i, filename := range []string{"late.ogg", "clip.mp3", "note.OGG", "memo.m4a"} {
		assert.Equal(filename, occurrences[i+1].Filename)
		assert.Empty(occurrences[i+1].OccurrenceRef, filename)
	}

	local, err := repo.ListMessageMediaOccurrences(ctx, "", retained.MessageID)
	require.NoError(err)
	require.Len(local, 5)
	assert.True(local[0].BytesArchived)
	assert.Empty(local[0].OccurrenceRef)
	_, err = repo.ListMessageMediaOccurrences(ctx, "reader", 0)
	require.Error(err)
}
