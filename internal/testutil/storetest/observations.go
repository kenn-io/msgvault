package storetest

import (
	"bytes"
	"log/slog"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/store/sqltrace"
)

func CaptureQueryLogs(t *testing.T) *bytes.Buffer {
	t.Helper()
	sqltrace.Configure(sqltrace.Options{FullTrace: true})
	t.Cleanup(func() { sqltrace.Configure(sqltrace.Options{}) })
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })
	return &logs
}

func MustPersonSnapshot(t *testing.T, st *store.Store, personID int64) *store.PersonVCardSnapshot {
	t.Helper()
	snapshot, err := st.LoadPersonVCardSnapshotContext(t.Context(), personID)
	require.NoError(t, err)
	return snapshot
}

func InsertProviderIdentity(t *testing.T, st *store.Store, personID int64, namespace, providerID string) {
	t.Helper()
	_, err := st.DB().ExecContext(t.Context(), st.Rebind(`
		INSERT INTO person_enrichment_provider_identities
			(person_id, provider_namespace, provider_person_id, confidence, verified_at)
		VALUES (?, ?, ?, 1000, ?)`), personID, namespace, providerID, time.Now().UTC())
	require.NoError(t, err)
}

func ProviderIdentityCount(t *testing.T, st *store.Store, personID int64) int {
	t.Helper()
	var count int
	require.NoError(t, st.DB().QueryRowContext(t.Context(), st.Rebind(
		`SELECT COUNT(*) FROM person_enrichment_provider_identities WHERE person_id = ?`),
		personID).Scan(&count))
	return count
}

func ObservedChatUsername(t *testing.T, st *store.Store, pid int64, service, username string) int64 {
	t.Helper()
	result, err := st.RecordContactObservationContext(t.Context(), pid, store.ParticipantContactObservationInput{
		AddressKind: store.ContactAddressUsername, ServiceSlug: &service, OriginalValue: username,
		Envelope: store.ValueEnvelopeInput{Source: store.ProvenanceArchiveObservation},
	})
	require.NoError(t, err)
	return result.Observation.Envelope.ID
}
