package store

import (
	"database/sql"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/peoplesweep"
	"go.kenn.io/msgvault/internal/personfacts"
)

func TestPersonSweepShowAttemptSnapshot(t *testing.T) {
	checks, must := assert.New(t), require.New(t)
	f := newPersonSweepApplyFixture(t, "snapshot", true)
	_, err := f.store.GetPersonSweepAttemptChangesContext(t.Context(), "missing")
	must.ErrorIs(err, sql.ErrNoRows)
	_, err = f.store.GetPersonSweepAttemptChangesContext(t.Context(), " ")
	must.ErrorContains(err, "ID is required")

	ctx, release, err := f.store.BeginReadSnapshotContext(t.Context())
	must.NoError(err)
	defer release()
	before, err := f.store.GetPersonSweepAttemptChangesContext(ctx, f.attemptID)
	must.NoError(err)
	checks.Equal(peoplesweep.AttemptRunning, before.Status)
	checks.Nil(before.CompletedAt)
	checks.Equal("unavailable", before.Generation.State)
	checks.Equal("no_generation_bound", before.Generation.Reason)
	checks.Empty(before.Targets)

	result, err := f.store.ApplyPersonSweep(t.Context(), f.request)
	must.NoError(err)
	pinned, err := f.store.GetPersonSweepAttemptChangesContext(ctx, f.attemptID)
	must.NoError(err)
	checks.Equal(before, pinned)
	release()

	got, err := f.store.GetPersonSweepAttemptChangesContext(t.Context(), f.attemptID)
	must.NoError(err)
	checks.Equal(f.runID, got.RunID)
	checks.Equal(personFactLedgerNow, got.StartedAt)
	checks.Equal(&f.request.CompletedAt, got.CompletedAt)
	checks.Equal("bound", got.Generation.State)
	checks.Equal(&result.Generation.GenerationID, got.Generation.ID)
	checks.Equal(1, got.WriteAttribution.ProjectedWriteCount)
	must.Len(got.Targets, 1)
	must.Len(got.Targets[0].Decisions, 1)
	d := got.Targets[0].Decisions[0]
	checks.Equal(personfacts.DecisionApplied, d.Action)
	checks.Equal(`"chat"`, d.Value)
	checks.Equal("unavailable", d.Replaced)
	must.Len(d.Evidence, 1)
	checks.Equal("Synthetic evidence snapshot", d.Evidence[0].Excerpt)
	checks.True(d.Evidence[0].Supported)
	must.NotNil(d.Projection)
	checks.Equal("current", d.Projection.State)

	_, err = f.store.SupersedePersonAttributeValueContext(t.Context(), PersonAttributeSupersedeInput{
		PersonID: f.personID, DefinitionSlug: AttributeSlugPrimaryChannel,
		At: &f.request.CompletedAt, ExpectedValueID: &d.Projection.RowID,
	})
	must.NoError(err)
	edited, err := f.store.GetPersonSweepAttemptChangesContext(t.Context(), f.attemptID)
	must.NoError(err)
	projection := edited.Targets[0].Decisions[0].Projection
	checks.Equal("changed", projection.State)
	checks.Equal("unavailable", projection.SupersededBy)
	_, err = f.store.db.ExecContext(t.Context(), "DELETE FROM person_attribute_values WHERE id = ?", d.Projection.RowID)
	must.NoError(err)
	deleted, err := f.store.GetPersonSweepAttemptChangesContext(t.Context(), f.attemptID)
	must.NoError(err)
	checks.Equal("unavailable", deleted.Targets[0].Decisions[0].Projection.State)
}

func TestPersonSweepShowEmploymentSource(t *testing.T) {
	f := newPersonSweepApplyFixture(t, "employment", true)
	f.request.Generation.Claims = []personfacts.ProposedClaim{
		personFactProjectionClaim(f.personID, projectionTargetBySlug(t, f.store, "employment"),
			`{"organization":{"name":"Example","domain":"company.example"},"title":"Engineer"}`, "employment"),
	}
	result, err := f.store.ApplyPersonSweep(t.Context(), f.request)
	require.NoError(t, err)
	require.Len(t, result.Generation.Projections, 1)
	before, err := f.store.GetPersonSweepAttemptChangesContext(t.Context(), f.attemptID)
	require.NoError(t, err)
	assert.Equal(t, "current", before.Targets[0].Decisions[0].Projection.State)
	row, err := f.store.GetEmploymentContext(t.Context(), result.Generation.Projections[0].RowID)
	require.NoError(t, err)
	_, err = f.store.UpdateEmploymentContext(t.Context(), row.ID, row.Revision, EmploymentInput{
		PersonID: f.personID, OrganizationID: row.OrganizationID, Title: row.Title, Source: ProvenanceUser,
	})
	require.NoError(t, err)
	after, err := f.store.GetPersonSweepAttemptChangesContext(t.Context(), f.attemptID)
	require.NoError(t, err)
	assert.Equal(t, "changed", after.Targets[0].Decisions[0].Projection.State)
}

func TestPersonSweepShowReplay(t *testing.T) {
	checks, must := assert.New(t), require.New(t)
	f := newPersonSweepApplyFixture(t, "replay", true)
	f.request.Generation.Claims[0].Evidence[0].Excerpt = ""
	f.request.Generation.Claims = append(f.request.Generation.Claims,
		personFactProjectionClaim(f.personID, f.targets[AttributeSlugAskMeAbout], "42", "invalid"))
	first, err := f.store.ApplyPersonFactGenerationContext(t.Context(), f.request.Generation, nil)
	must.NoError(err)
	_, err = f.store.ApplyPersonSweep(t.Context(), f.request)
	must.NoError(err)
	got, err := f.store.GetPersonSweepAttemptChangesContext(t.Context(), f.attemptID)
	must.NoError(err)
	checks.Equal(&first.GenerationID, got.Generation.ID)
	checks.Zero(got.WriteAttribution.ProjectedWriteCount)
	checks.Equal("unavailable", got.WriteAttribution.PerRow)
	must.Len(got.Targets, 2)
	for _, target := range got.Targets {
		must.Len(target.Decisions, 1)
		d := target.Decisions[0]
		if target.Key == f.targets[AttributeSlugAskMeAbout].Key {
			checks.Equal(personfacts.DecisionInvalid, d.Action)
			checks.Equal(personfacts.ReasonMalformedValue, d.Reason)
			checks.Empty(d.Evidence)
		} else {
			checks.Equal(personfacts.DecisionApplied, d.Action)
			must.Len(d.Evidence, 1)
			checks.False(d.Evidence[0].ExcerptRemoved)
		}
	}
}

func TestPersonSweepShowReconsideredClaims(t *testing.T) {
	checks, must := assert.New(t), require.New(t)
	f := newPersonSweepApplyFixture(t, "reactivate", false)
	target := f.targets[AttributeSlugAskMeAbout]
	seed := personFactProjectionInput(f.personID, "seed", []personfacts.ProposedClaim{
		personFactProjectionClaim(f.personID, target, `"sailing"`, "sailing"),
		personFactProjectionClaim(f.personID, target, `"ceramics"`, "ceramics"),
	}, nil)
	_, err := f.store.ApplyPersonFactGenerationContext(t.Context(), seed, nil)
	must.NoError(err)
	evidence, err := f.store.ListPersonFactEvidenceContext(t.Context(), f.personID, personfacts.EvidenceFilter{Limit: 10})
	must.NoError(err)
	must.Len(evidence, 2)
	key := evidence[0].Key
	off := personFactProjectionInput(f.personID, "off", nil, []personfacts.EvidenceStatusChange{{
		EvidenceKey: key, SourceVersion: "source-v1", Reason: personfacts.EvidenceStatusScopeUnlinked,
	}})
	_, err = f.store.ApplyPersonFactGenerationContext(t.Context(), off, nil)
	must.NoError(err)
	f.request.Generation.ResolvedAt = personFactLedgerNow.Add(time.Second)
	f.request.Generation.EvidenceStatusChanges = []personfacts.EvidenceStatusChange{{
		EvidenceKey: key, SourceVersion: "source-v1", Supported: true, Reason: personfacts.EvidenceStatusScopeRelinked,
	}}
	_, err = f.store.ApplyPersonSweep(t.Context(), f.request)
	must.NoError(err)
	got, err := f.store.GetPersonSweepAttemptChangesContext(t.Context(), f.attemptID)
	must.NoError(err)
	checks.Equal(1, got.WriteAttribution.ProjectedWriteCount)
	checks.Equal("unavailable", got.WriteAttribution.PerRow)
	must.Len(got.Targets, 1)
	must.Len(got.Targets[0].Decisions, 2)
	for _, d := range got.Targets[0].Decisions {
		checks.Equal(personfacts.DecisionApplied, d.Action)
		must.Len(d.Evidence, 1)
		checks.Equal("Synthetic evidence "+strings.Trim(d.Value, `"`), d.Evidence[0].Excerpt)
		checks.True(d.Evidence[0].Supported)
	}
	checks.Equal([]peoplesweep.AttemptEvidenceStatus{{
		EvidenceKey: key, SourceVersion: "source-v1", Supported: true, Reason: personfacts.EvidenceStatusScopeRelinked,
	}}, got.EvidenceStatusEvents)
}

func TestPersonSweepShowBrief(t *testing.T) {
	f := newPersonSweepApplyFixture(t, "show-brief", true)
	f.request.Batches = append(f.request.Batches, reserveBriefCall(t, f, strings.Repeat("1", 64)))
	f.request.Usage = addBriefUsage(f.request.Usage, peoplesweep.Usage{Requests: 1,
		InputTokens: 3, OutputTokens: 2, EstimatedCostMicroUSD: 5})
	f.request.Brief = briefApplyResult(f.personID, "person-sweep/v1:brief-a")
	_, err := f.store.applyPersonSweepWithAligner(t.Context(), f.request, &stubBriefAligner{})
	require.NoError(t, err)
	got, err := f.store.GetPersonSweepAttemptChangesContext(t.Context(), f.attemptID)
	require.NoError(t, err)
	assert.Equal(t, []peoplesweep.AttemptBrief{{
		Version: 1, Status: PersonBriefStatusCurrent, GeneratedAt: f.request.Brief.GeneratedAt,
	}}, got.Briefs)
}
