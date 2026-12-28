package valuetest

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/msgvault/internal/store"
)

func TestParseProvenance(t *testing.T) {
	for _, provenance := range store.AllProvenances {
		parsed, err := store.ParseProvenance("  " + string(provenance) + "  ")
		require.NoError(t, err)
		assert.Equal(t, provenance, parsed)
	}

	for _, raw := range []string{"", "   ", "User", "guessed", "USER"} {
		_, err := store.ParseProvenance(raw)
		require.ErrorIs(t, err, store.ErrInvalidProvenance)
	}
}

func TestProvenanceIsDeclaredSplitsDeclaredFromDerived(t *testing.T) {
	for _, declared := range []store.Provenance{
		store.ProvenanceUser, store.ProvenanceCardDAVImport, store.ProvenanceVCardImport,
	} {
		assert.True(t, declared.IsDeclared(), "%s is declared data", declared)
	}
	for _, derived := range []store.Provenance{
		store.ProvenanceArchiveObservation, store.ProvenanceExtraction,
		store.ProvenanceEnrichment, store.ProvenanceSystem,
	} {
		assert.False(t, derived.IsDeclared(), "%s is derived or suggested", derived)
	}
}

func TestProvenanceCheckValuesCoversEveryVocabularyEntry(t *testing.T) {
	clause := store.ProvenanceCheckValues()
	for _, provenance := range store.AllProvenances {
		assert.Contains(t, clause, "'"+string(provenance)+"'")
	}
	assert.Equal(t,
		"'user', 'carddav_import', 'vcard_import', 'archive_observation', "+
			"'extraction', 'enrichment', 'system'", clause)
}
