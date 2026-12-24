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
	for _, id := range []string{"missing", ""} {
		_, err := f.store.GetPersonSweepAttemptChangesContext(t.Context(), id)
		must.ErrorIs(err, sql.ErrNoRows)
		checks.NotContains(err.Error(), sql.ErrNoRows.Error())
	}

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
	checks.Equal(1, got.ProjectedWriteCount)
	must.Len(got.Targets, 1)
	must.Len(got.Targets[0].Decisions, 1)
	d := got.Targets[0].Decisions[0]
	checks.Equal(personfacts.DecisionApplied, d.Action)
	checks.Equal(`"chat"`, d.Value)
	checks.Empty(d.Replaced)
	checks.Empty(d.ReplacedReason)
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
	checks.Equal("superseded", projection.State)
	_, err = f.store.DB().ExecContext(t.Context(),
		f.store.Rebind("DELETE FROM person_attribute_values WHERE id = ?"), d.Projection.RowID)
	must.NoError(err)
	deleted, err := f.store.GetPersonSweepAttemptChangesContext(t.Context(), f.attemptID)
	must.NoError(err)
	checks.Equal("unavailable", deleted.Targets[0].Decisions[0].Projection.State)
}

func TestPersonSweepShowRetiredAttribute(t *testing.T) {
	f := newPersonSweepApplyFixture(t, "retire", true)
	ctx := t.Context()
	target := f.targets[AttributeSlugPrimaryChannel]
	initial := personFactProjectionClaim(f.personID, target, `"chat"`, "initial")
	initial.Confidence.ReportedScore = 0
	first, err := f.store.ApplyPersonFactGenerationContext(ctx, personFactProjectionInput(
		f.personID, "initial", []personfacts.ProposedClaim{initial}, nil), nil)
	require.NoError(t, err)

	correction := &f.request.Generation.Claims[0]
	correction.Relation = personfacts.RelationSupersede
	correction.Confidence.ReportedScore = 1000
	f.request.Generation.ResolvedAt = personFactLedgerNow.Add(time.Second)
	_, err = f.store.ApplyPersonSweep(ctx, f.request)
	require.NoError(t, err)
	retirement := func() peoplesweep.AttemptDecision {
		t.Helper()
		got, err := f.store.GetPersonSweepAttemptChangesContext(ctx, f.attemptID)
		require.NoError(t, err)
		require.Len(t, got.Targets, 1)
		for _, d := range got.Targets[0].Decisions {
			if d.Outcome != nil && *d.Outcome == personfacts.OutcomeValueRetired {
				require.NotNil(t, d.Projection)
				return d
			}
		}
		require.FailNow(t, "missing retirement decision")
		return peoplesweep.AttemptDecision{}
	}
	copySweepAttempt(t, f, "first", first.GenerationID)
	prior, err := f.store.GetPersonSweepAttemptChangesContext(ctx, "first")
	require.NoError(t, err)
	assert.Equal(t, "superseded", prior.Targets[0].Decisions[0].Projection.State)
	assert.Equal(t, f.attemptID, prior.Targets[0].Decisions[0].Projection.SupersededByAttemptID)
	d := retirement()
	assert.Equal(t, "current", d.Projection.State)
	assert.Empty(t, d.Projection.SupersededByAttemptID)
	assert.Equal(t, `"chat"`, d.Replaced)
	assert.Empty(t, d.ReplacedReason)
	_, err = f.store.DB().ExecContext(ctx,
		f.store.Rebind("DELETE FROM person_attribute_values WHERE id = ?"), d.Projection.RowID)
	require.NoError(t, err)
	missing := retirement()
	assert.Empty(t, missing.Replaced)
	assert.Equal(t, "no_predecessor_link", missing.ReplacedReason)
}

func TestPersonSweepShowEmploymentSource(t *testing.T) {
	f := newPersonSweepApplyFixture(t, "employment", true)
	target := projectionTargetBySlug(t, f.store, "employment")
	seed := personFactProjectionClaim(f.personID, target, `{"organization":{"name":"Example","domain":"company.example"},"title":"Engineer"}`, "seed")
	_, err := f.store.ApplyPersonFactGenerationContext(t.Context(), personFactProjectionInput(f.personID, "seed", []personfacts.ProposedClaim{seed}, nil), nil)
	require.NoError(t, err)
	f.request.Generation.Claims = []personfacts.ProposedClaim{
		personFactProjectionClaim(f.personID, target,
			`{"organization":{"name":"Example","domain":"company.example"},"title":"Engineer","department":"Systems"}`, "employment"),
	}
	result, err := f.store.ApplyPersonSweep(t.Context(), f.request)
	require.NoError(t, err)
	require.Len(t, result.Generation.Projections, 1)
	state := func() string {
		t.Helper()
		got, err := f.store.GetPersonSweepAttemptChangesContext(t.Context(), f.attemptID)
		require.NoError(t, err)
		for _, d := range got.Targets[0].Decisions {
			if d.Action == personfacts.DecisionApplied && d.Projection != nil {
				return d.Projection.State
			}
		}
		return "missing"
	}
	assert.Equal(t, "current", state())
	row, err := f.store.GetEmploymentContext(t.Context(), result.Generation.Projections[0].RowID)
	require.NoError(t, err)
	require.Greater(t, row.Revision, int64(1))
	swept := row
	retitle := func(value *string) {
		t.Helper()
		row, err = f.store.UpdateEmploymentContext(t.Context(), row.ID, row.Revision, EmploymentInput{
			PersonID: f.personID, OrganizationID: row.OrganizationID, IsCurrent: new(true), Title: value,
			Department: row.Department, Source: row.Source, SourceRef: row.SourceRef,
		})
		require.NoError(t, err)
	}
	retitle(new("Manager"))
	assert.Equal(t, "superseded", state())
	retitle(swept.Title)
	assert.Equal(t, "current", state())
	other, err := f.store.CreateOrganizationContext(t.Context(), OrganizationInput{Name: "Other", Kind: OrganizationKindCompany})
	require.NoError(t, err)
	for _, edit := range []EmploymentInput{
		{PersonID: f.personID, OrganizationID: row.OrganizationID, IsCurrent: new(false), Title: row.Title, Department: row.Department, Source: row.Source, SourceRef: row.SourceRef},
		{PersonID: f.personID, OrganizationID: other.ID, IsCurrent: new(true), Title: row.Title, Department: row.Department, Source: row.Source, SourceRef: row.SourceRef},
	} {
		row, err = f.store.UpdateEmploymentContext(t.Context(), row.ID, row.Revision, edit)
		require.NoError(t, err)
		assert.Equal(t, "superseded", state())
	}
	row, err = f.store.UpdateEmploymentContext(t.Context(), row.ID, row.Revision, EmploymentInput{
		PersonID: f.personID, OrganizationID: row.OrganizationID, Title: new("Manager"),
		Source: row.Source, SourceRef: row.SourceRef,
	})
	require.NoError(t, err)
	assert.Equal(t, "superseded", state())
	row, err = f.store.EndEmploymentContext(t.Context(), row.ID, row.Revision, PartialDate{Year: new(2026), Month: new(12)})
	require.NoError(t, err)
	assert.Equal(t, "superseded", state())
	_, err = f.store.UpdateEmploymentContext(t.Context(), row.ID, row.Revision, EmploymentInput{
		PersonID: f.personID, OrganizationID: swept.OrganizationID, IsCurrent: new(true),
		Title: swept.Title, Department: swept.Department, Source: ProvenanceUser,
	})
	require.NoError(t, err)
	assert.Equal(t, "superseded", state())
}

func TestPersonSweepShowEndedJob(t *testing.T) {
	f := newPersonSweepApplyFixture(t, "end-job", true)
	ctx := t.Context()
	target := projectionTargetBySlug(t, f.store, "employment")
	const job = `{"organization":{"name":"Example","domain":"company.example"},"title":"Engineer"}`
	seed := personFactProjectionClaim(f.personID, target, job, "seed")
	seed.Confidence.ReportedScore = 0
	initial, err := f.store.ApplyPersonFactGenerationContext(ctx, personFactProjectionInput(f.personID, "seed", []personfacts.ProposedClaim{seed}, nil), nil)
	require.NoError(t, err)
	end := personFactProjectionClaim(f.personID, target, job, "employment")
	end.Relation = personfacts.RelationSupersede
	end.Confidence.ReportedScore = 1000
	f.request.Generation.Claims = []personfacts.ProposedClaim{end}
	f.request.Generation.ResolvedAt = personFactLedgerNow.Add(time.Second)
	_, err = f.store.ApplyPersonSweep(ctx, f.request)
	require.NoError(t, err)
	copySweepAttempt(t, f, "initial", initial.GenerationID)

	decision := func(attemptID string) peoplesweep.AttemptDecision {
		t.Helper()
		got, err := f.store.GetPersonSweepAttemptChangesContext(ctx, attemptID)
		require.NoError(t, err)
		require.Len(t, got.Targets, 1)
		require.Len(t, got.Targets[0].Decisions, 1)
		require.NotNil(t, got.Targets[0].Decisions[0].Projection)
		return got.Targets[0].Decisions[0]
	}
	ended := decision(f.attemptID)
	require.Equal(t, personfacts.OutcomeValueRetired, *ended.Outcome)
	// Model a recorded retirement that mentions a role the job never had.
	const withRole = `{"organization":{"name":"Example","domain":"company.example"},"title":"Engineer","role":"Platform"}`
	_, err = f.store.DB().ExecContext(ctx, f.store.Rebind(`UPDATE person_fact_claims SET normalized_value_json = ? WHERE claim_key = ?`), withRole, ended.ClaimKey)
	require.NoError(t, err)
	ended = decision(f.attemptID)
	require.JSONEq(t, withRole, ended.NormalizedValue)
	assert.Equal(t, "current", ended.Projection.State)
	assert.JSONEq(t, job, ended.Replaced)
	assert.Empty(t, ended.ReplacedReason)
	first := decision("initial")
	assert.Equal(t, "superseded", first.Projection.State)
	assert.Equal(t, f.attemptID, first.Projection.SupersededByAttemptID)
	assert.Equal(t, "no_predecessor_link", first.ReplacedReason)

	row, err := f.store.GetEmploymentContext(ctx, ended.Projection.RowID)
	require.NoError(t, err)
	_, err = f.store.UpdateEmploymentContext(ctx, row.ID, row.Revision, EmploymentInput{
		PersonID: f.personID, OrganizationID: row.OrganizationID, Title: row.Title,
		Source: row.Source, SourceRef: row.SourceRef, EndDate: &PartialDate{Year: new(2020)},
	})
	require.NoError(t, err)
	assert.Equal(t, "superseded", decision(f.attemptID).Projection.State)
}

func TestPersonSweepShowJobSupersededByNextAttempt(t *testing.T) {
	f := newPersonSweepApplyFixture(t, "next-job", true)
	ctx := t.Context()
	target := projectionTargetBySlug(t, f.store, "employment")
	apply := func(key, title string, score int) int64 {
		t.Helper()
		claim := personFactProjectionClaim(f.personID, target,
			`{"organization":{"name":"Example","domain":"company.example"},"title":"Engineer","department":"`+title+`"}`, key)
		claim.Confidence.ReportedScore = score
		input := personFactProjectionInput(f.personID, key, []personfacts.ProposedClaim{claim}, nil)
		input.ResolvedAt = personFactLedgerNow.Add(time.Duration(score) * time.Second)
		result, err := f.store.ApplyPersonFactGenerationContext(ctx, input, nil)
		require.NoError(t, err)
		require.Len(t, result.Projections, 1)
		return result.GenerationID
	}
	for i, id := range []string{"first", "next", "latest"} {
		copySweepAttempt(t, f, id, apply(id, id, 500+i*200))
	}
	_, err := f.store.DB().ExecContext(ctx, "UPDATE person_sweep_attempts SET projected_write_count = 1")
	require.NoError(t, err)

	got, err := f.store.GetPersonSweepAttemptChangesContext(ctx, "first")
	require.NoError(t, err)
	projection := got.Targets[0].Decisions[0].Projection
	require.NotNil(t, projection)
	assert.Equal(t, "superseded", projection.State)
	assert.Equal(t, "next", projection.SupersededByAttemptID)
}

func TestPersonSweepShowReplay(t *testing.T) {
	checks, must := assert.New(t), require.New(t)
	f := newPersonSweepApplyFixture(t, "replay", true)
	// An originally empty excerpt must not be marked as removed on replay.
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
	checks.Zero(got.ProjectedWriteCount)
	must.Len(got.Targets, 2)
	for _, target := range got.Targets {
		must.Len(target.Decisions, 1)
		d := target.Decisions[0]
		if target.Key == f.targets[AttributeSlugAskMeAbout].Key {
			checks.Equal(personfacts.DecisionInvalid, d.Action)
			checks.Empty(d.NormalizedValue)
			checks.Equal(personfacts.ReasonMalformedValue, d.Reason)
			checks.Empty(d.Evidence)
		} else {
			checks.Equal(personfacts.DecisionApplied, d.Action)
			must.Len(d.Evidence, 1)
			checks.Empty(d.Evidence[0].Excerpt)
			checks.False(d.Evidence[0].ExcerptRemoved)
		}
	}
}

func TestPersonSweepShowScopesDecisionsToAttempt(t *testing.T) {
	f := newPersonSweepApplyFixture(t, "original", true)
	ctx := t.Context()
	_, err := f.store.ApplyPersonSweep(ctx, f.request)
	require.NoError(t, err)
	later := personFactProjectionInput(f.personID, "later", []personfacts.ProposedClaim{
		personFactProjectionClaim(f.personID, f.targets[AttributeSlugAskMeAbout], `"sailing"`, "later"),
	}, nil)
	later.ResolvedAt = personFactLedgerNow.Add(time.Hour)
	second, err := f.store.ApplyPersonFactGenerationContext(ctx, later, nil)
	require.NoError(t, err)
	copySweepAttempt(t, f, "later", second.GenerationID)

	for id, value := range map[string]string{f.attemptID: `"chat"`, "later": `"sailing"`} {
		got, err := f.store.GetPersonSweepAttemptChangesContext(ctx, id)
		require.NoError(t, err)
		require.Len(t, got.Targets, 1)
		require.Len(t, got.Targets[0].Decisions, 1)
		assert.Equal(t, value, got.Targets[0].Decisions[0].Value)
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
	checks.Equal(1, got.ProjectedWriteCount)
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

func TestPersonSweepShowReplacement(t *testing.T) {
	f := newPersonSweepApplyFixture(t, "replace", true)
	ctx := t.Context()
	seed := personFactProjectionClaim(f.personID, f.targets[AttributeSlugPrimaryChannel], `"email"`, "initial")
	seed.Confidence.ReportedScore = 0
	initial, err := f.store.ApplyPersonFactGenerationContext(ctx, personFactProjectionInput(f.personID, "initial", []personfacts.ProposedClaim{seed}, nil), nil)
	require.NoError(t, err)
	f.request.Generation.Claims[0].Confidence.ReportedScore = 1000
	f.request.Generation.ResolvedAt = personFactLedgerNow.Add(time.Second)
	_, err = f.store.ApplyPersonSweep(ctx, f.request)
	require.NoError(t, err)
	got, err := f.store.GetPersonSweepAttemptChangesContext(ctx, f.attemptID)
	require.NoError(t, err)
	var replaced string
	for _, d := range got.Targets[0].Decisions {
		if d.Action == personfacts.DecisionApplied {
			replaced = d.Replaced
		}
	}
	assert.Equal(t, `"email"`, replaced)
	copySweepAttempt(t, f, "initial", initial.GenerationID)
	prior, err := f.store.GetPersonSweepAttemptChangesContext(ctx, "initial")
	require.NoError(t, err)
	projection := prior.Targets[0].Decisions[0].Projection
	require.NotNil(t, projection)
	assert.Equal(t, "superseded", projection.State)
	assert.Equal(t, f.attemptID, projection.SupersededByAttemptID)
	assert.Equal(t, `"chat"`, projection.SuccessorValue)

	// A second matching row makes the successor uncertain.
	_, err = f.store.DB().ExecContext(ctx, f.store.Rebind(`INSERT INTO person_attribute_values
		(person_id, definition_id, ordinal, value_text, active_from, active_until, created_at, superseded_at, source)
		SELECT person_id, definition_id, ordinal, 'other', active_from, active_until, superseded_at, superseded_at, source
		FROM person_attribute_values WHERE id = ?`), projection.RowID)
	require.NoError(t, err)
	ambiguous, err := f.store.GetPersonSweepAttemptChangesContext(ctx, "initial")
	require.NoError(t, err)
	unknown := ambiguous.Targets[0].Decisions[0].Projection
	assert.Empty(t, unknown.SupersededByAttemptID)
	assert.Empty(t, unknown.SuccessorValue)
}

func copySweepAttempt(t *testing.T, f personSweepApplyFixture, id string, generationID int64) {
	t.Helper()
	_, err := f.store.DB().ExecContext(t.Context(), f.store.Rebind(`INSERT INTO person_sweep_attempts
		(id, run_id, person_id, lease_fence, mode, status, cursor_envelope_json, envelope_hash, program_fingerprint, catalog_fingerprint, provider_fingerprint, generation_id, started_at)
		SELECT ?, run_id, person_id, lease_fence, mode, status, cursor_envelope_json, envelope_hash, program_fingerprint, catalog_fingerprint, provider_fingerprint, ?, started_at
		FROM person_sweep_attempts WHERE id = ?`), id, generationID, f.attemptID)
	require.NoError(t, err)
}

func TestPersonSweepShowExpiredJob(t *testing.T) {
	f := newPersonSweepApplyFixture(t, "expire-job", true)
	ctx := t.Context()
	target := projectionTargetBySlug(t, f.store, "employment")
	const job = `{"organization":{"name":"Example","domain":"company.example"},"title":"Engineer"}`
	validUntil := personFactLedgerNow.Add(48 * time.Hour)
	seed := personFactProjectionClaim(f.personID, target, job, "seed")
	seed.ValidUntil = &validUntil
	_, err := f.store.ApplyPersonFactGenerationContext(ctx, personFactProjectionInput(f.personID, "seed", []personfacts.ProposedClaim{seed}, nil), nil)
	require.NoError(t, err)
	expired := personFactProjectionClaim(f.personID, target, job, "employment")
	expired.ValidUntil = &validUntil
	f.request.Generation.Claims = []personfacts.ProposedClaim{expired}
	f.request.Generation.ResolvedAt = personFactLedgerNow.Add(96 * time.Hour)
	_, err = f.store.ApplyPersonSweep(ctx, f.request)
	require.NoError(t, err)

	got, err := f.store.GetPersonSweepAttemptChangesContext(ctx, f.attemptID)
	require.NoError(t, err)
	var ended []peoplesweep.AttemptDecision
	for _, d := range got.Targets[0].Decisions {
		if d.Outcome != nil && *d.Outcome == personfacts.OutcomeValueRetired {
			ended = append(ended, d)
		}
	}
	require.Len(t, ended, 1)
	require.Equal(t, personfacts.ReasonOutsideValidity, ended[0].Reason)
	require.NotNil(t, ended[0].Projection)
	assert.Equal(t, "current", ended[0].Projection.State)
}

func TestPersonSweepShowReconfirmedJob(t *testing.T) {
	f := newPersonSweepApplyFixture(t, "reconfirm-job", true)
	ctx := t.Context()
	target := projectionTargetBySlug(t, f.store, "employment")
	const job = `{"organization":{"name":"Example","domain":"company.example"},"title":"Engineer"}`
	const changed = `{"organization":{"name":"Example","domain":"company.example"},"title":"Engineer","department":"Systems"}`
	seed := personFactProjectionClaim(f.personID, target, job, "seed")
	_, err := f.store.ApplyPersonFactGenerationContext(ctx, personFactProjectionInput(f.personID, "seed", []personfacts.ProposedClaim{seed}, nil), nil)
	require.NoError(t, err)
	f.request.Generation.Claims = []personfacts.ProposedClaim{personFactProjectionClaim(f.personID, target, changed, "employment")}
	f.request.Generation.ResolvedAt = personFactLedgerNow.Add(time.Second)
	_, err = f.store.ApplyPersonSweep(ctx, f.request)
	require.NoError(t, err)
	later := func(id, value string, after time.Duration) {
		t.Helper()
		input := personFactProjectionInput(f.personID, id,
			[]personfacts.ProposedClaim{personFactProjectionClaim(f.personID, target, value, id)}, nil)
		input.ResolvedAt = personFactLedgerNow.Add(after)
		result, err := f.store.ApplyPersonFactGenerationContext(ctx, input, nil)
		require.NoError(t, err)
		copySweepAttempt(t, f, id, result.GenerationID)
		_, err = f.store.DB().ExecContext(ctx, f.store.Rebind(
			"UPDATE person_sweep_attempts SET projected_write_count = ? WHERE id = ?"), len(result.Projections), id)
		require.NoError(t, err)
	}
	projection := func() *peoplesweep.AttemptProjection {
		t.Helper()
		got, err := f.store.GetPersonSweepAttemptChangesContext(ctx, f.attemptID)
		require.NoError(t, err)
		for _, d := range got.Targets[0].Decisions {
			if d.Action == personfacts.DecisionApplied && d.Projection != nil {
				return d.Projection
			}
		}
		require.FailNow(t, "missing applied decision")
		return nil
	}

	later("reconfirm", changed, time.Hour)
	assert.Equal(t, "current", projection().State, "a reconfirmed job is unchanged")
	assert.Empty(t, projection().SupersededByAttemptID)

	later("change", `{"organization":{"name":"Example","domain":"company.example"},"title":"Engineer","department":"Research"}`, 2*time.Hour)
	assert.Equal(t, "superseded", projection().State)
	assert.Equal(t, "change", projection().SupersededByAttemptID)
}
