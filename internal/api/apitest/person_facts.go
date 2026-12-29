package apitest

import (
	"encoding/json/jsontext"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/personfacts"
	"go.kenn.io/msgvault/internal/store"
)

var personFactAPINow = time.Date(2026, time.August, 22, 12, 0, 0, 0, time.UTC)

func SeedPersonFactTargets(t *testing.T, st *store.Store) (int64, map[string]personfacts.TargetDescriptor) {
	t.Helper()
	participantID := MustParticipant(t, st, "facts@example.test", "facts", "example.test")
	person, _, err := st.CreatePersonFromParticipant(participantID)
	require.NoError(t, err)
	_, err = st.SetPersonTrackingContext(t.Context(), person.ID, true)
	require.NoError(t, err)
	catalog, err := st.BuildPersonFactCatalogContext(t.Context(), true)
	require.NoError(t, err)
	targets := make(map[string]personfacts.TargetDescriptor)
	for _, target := range catalog.Targets {
		targets[target.Slug] = target
	}
	require.Contains(t, targets, store.AttributeSlugPrimaryChannel)
	return person.ID, targets
}

func ApplyPersonFactGeneration(
	t *testing.T, st *store.Store, personID int64, target personfacts.TargetDescriptor,
	suffix, submitted string,
) {
	t.Helper()
	subject := personID
	_, err := st.ApplyPersonFactGenerationContext(t.Context(), personfacts.GenerationInput{
		PersonID: personID,
		SourceCursors: []personfacts.SourceCursor{{
			Lane: "fixture", Start: suffix, End: suffix + "-end",
		}},
		ProgramID: "fixture-program", ProgramVersion: "v1",
		ProgramFingerprint: strings.Repeat("a", 64), CatalogFingerprint: "fixture-catalog",
		Provider: "fixture-provider-secret", ProviderVersion: "v1",
		Model: "fixture-model", ModelVersion: "v1", ResolvedAt: personFactAPINow,
		Policy: personfacts.PolicyContext{ProviderPolicyFingerprint: "fixture-policy"},
		Claims: []personfacts.ProposedClaim{{
			Target: target, Relation: personfacts.RelationSupport,
			SubmittedValue: jsontext.Value(submitted), Origin: personfacts.OriginExtraction,
			Confidence: personfacts.ConfidenceInputs{ReportedScore: 900},
			Evidence: []personfacts.EvidenceInput{{
				PersonID: personID, SourceClass: personfacts.EvidencePublic,
				Directness: personfacts.DirectSelf, Authority: personfacts.AuthorityAuthoritative,
				SourceURL: "https://example.test/" + suffix, SubjectPersonID: &subject,
				SubjectRef: "synthetic-person", Excerpt: "Synthetic archive payload " + suffix,
				SourceVersion: "source-v1", EventTime: personFactAPINow.Add(-time.Hour),
				RecordedTime: personFactAPINow, IdentityScore: 990,
			}},
		}},
	}, nil)
	require.NoError(t, err)
}

func ApplyPersonFactStatus(
	t *testing.T, st *store.Store, personID int64, evidenceKey, suffix string,
	supported bool, reason personfacts.EvidenceStatusReason,
) {
	t.Helper()
	_, err := st.ApplyPersonFactGenerationContext(t.Context(), personfacts.GenerationInput{
		PersonID: personID,
		SourceCursors: []personfacts.SourceCursor{{
			Lane: "fixture-status", Start: suffix, End: suffix + "-end",
		}},
		ProgramID: "fixture-program", ProgramVersion: "v1",
		ProgramFingerprint: strings.Repeat("a", 64), CatalogFingerprint: "fixture-catalog",
		Provider: "fixture-provider-secret", ProviderVersion: "v1",
		ResolvedAt: personFactAPINow.Add(time.Duration(len(suffix)) * time.Minute),
		Policy:     personfacts.PolicyContext{ProviderPolicyFingerprint: "fixture-policy"},
		EvidenceStatusChanges: []personfacts.EvidenceStatusChange{{
			EvidenceKey: evidenceKey, SourceVersion: "source-v1",
			Supported: supported, Reason: reason,
		}},
	}, nil)
	require.NoError(t, err)
}
