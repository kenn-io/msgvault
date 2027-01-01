package personenrichment_test

import (
	"encoding/json"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/personenrichment"
	"go.kenn.io/msgvault/internal/personfacts"
)

func TestBuildRequestEmitsOnlyMinimumAllowedIdentityAndExactTargets(t *testing.T) {
	checks := assert.New(t)
	requirements := require.New(t)
	target := requestTarget("attribute:bio", false)
	input := personenrichment.RequestInput{
		PersonID: 41, PersonRevision: 7,
		Names:             []personenrichment.IdentityCandidate{{StableID: 10, Value: " Alice Example ", Primary: true, ActiveFrom: requestTime(1)}},
		Emails:            []personenrichment.IdentityCandidate{{StableID: 20, Value: " ALICE@EXAMPLE.COM ", Primary: true, ActiveFrom: requestTime(2)}},
		Phones:            []personenrichment.IdentityCandidate{{StableID: 30, Value: "+1 415 555 0123", Primary: true, ActiveFrom: requestTime(3)}},
		CurrentCompanies:  []personenrichment.IdentityCandidate{{StableID: 40, Value: "Private Attribute Sentinel LLC", Primary: true, ActiveFrom: requestTime(4)}},
		PublicProfileURLs: []personenrichment.IdentityCandidate{{StableID: 50, Value: "https://example.com/CHAT_SENTINEL", Primary: true, ActiveFrom: requestTime(5)}},
		Catalog:           personfacts.Catalog{Version: "1", Targets: []personfacts.TargetDescriptor{target}},
		Trigger:           personenrichment.Trigger{Kind: personenrichment.TriggerIdentity, Generation: "person-revision:7"},
	}
	profile := personenrichment.ProviderProfile{
		Fingerprint: "profile-fingerprint", AllowedIdentifiers: []personenrichment.IdentifierClass{
			personenrichment.IdentifierEmail, personenrichment.IdentifierName,
		}, Targets: []personfacts.TargetDescriptor{target},
	}

	request, hashes, err := personenrichment.BuildRequest(input, profile)
	requirements.NoError(err)
	checks.NotEmpty(hashes.PayloadHash)
	checks.Regexp(`^[a-f0-9]{64}$`, hashes.RequestHash)
	checks.Equal(hashes.RequestHash, request.RequestHash)

	encoded, err := json.Marshal(request)
	requirements.NoError(err)
	want := `{"request_hash":"` + hashes.RequestHash + `","identity":{"name":"alice example","email":"alice@example.com"},"targets":[{"kind":"attribute","key":"attribute:bio","revision":"sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","universal_id":"attribute:bio","slug":"bio","description":"Public bio","value_type":"text","cardinality":"single","choices":[],"fields":[],"sensitive":false}]}`
	checks.JSONEq(want, string(encoded))
	checks.NotContains(string(encoded), "phone")
	checks.NotContains(string(encoded), "current_company")
	checks.NotContains(string(encoded), "public_profile_urls")
	checks.NotContains(string(encoded), "CHAT_SENTINEL")
	checks.NotContains(string(encoded), "Private Attribute Sentinel")
}

func TestBuildRequestTypesCannotRepresentArchiveOrLocalPersonContent(t *testing.T) {
	for _, typ := range []reflect.Type{
		reflect.TypeFor[personenrichment.Request](),
		reflect.TypeFor[personenrichment.Identity](),
	} {
		for field := range typ.Fields() {
			searchable := strings.ToLower(field.Name + " " + field.Tag.Get("json"))
			for _, forbidden := range []string{
				"chat", "message", "email_body", "emailbody", "meeting", "archive",
				"excerpt", "private", "attribute", "person_id", "personid",
			} {
				assert.NotContains(t, searchable, forbidden, "%s.%s exposes forbidden content", typ.Name(), field.Name)
			}
		}
	}
}

func TestBuildRequestSelectsOneDeterministicEligibleIdentityPerClass(t *testing.T) {
	checks := assert.New(t)
	requirements := require.New(t)
	target := requestTarget("attribute:bio", false)
	input := personenrichment.RequestInput{
		PersonID: 41,
		Names: []personenrichment.IdentityCandidate{
			{StableID: 9, Value: "Newest Secondary", ActiveFrom: requestTime(9)},
			{StableID: 7, Value: "Older Primary", Primary: true, ActiveFrom: requestTime(3)},
			{StableID: 3, Value: "Chosen Primary", Primary: true, ActiveFrom: requestTime(8)},
			{StableID: 4, Value: "Higher ID Primary", Primary: true, ActiveFrom: requestTime(8)},
		},
		Emails: []personenrichment.IdentityCandidate{
			{StableID: 1, Value: "not selected@example.com", ActiveFrom: requestTime(10)},
			{StableID: 2, Value: " CHOSEN@EXAMPLE.COM ", Primary: true, ActiveFrom: requestTime(1)},
		},
		Phones: []personenrichment.IdentityCandidate{
			{StableID: 1, Value: "invalid", Primary: true, ActiveFrom: requestTime(10)},
			{StableID: 2, Value: "415-555-0123", ActiveFrom: requestTime(1)},
		},
		CurrentCompanies: []personenrichment.IdentityCandidate{{StableID: 1, Value: " Acme Labs ", ActiveFrom: requestTime(1)}},
		PublicProfileURLs: []personenrichment.IdentityCandidate{
			{StableID: 4, Value: "https://example.com/b?utm_source=x"},
			{StableID: 3, Value: "HTTPS://EXAMPLE.COM/a/#fragment"},
			{StableID: 2, Value: "https://example.com/b"},
			{StableID: 1, Value: "not a URL", Primary: true},
		},
		Catalog: personfacts.Catalog{Targets: []personfacts.TargetDescriptor{target}},
		Trigger: personenrichment.Trigger{Kind: personenrichment.TriggerTracked, Generation: "tracked:41"},
	}
	profile := personenrichment.ProviderProfile{
		Fingerprint: "profile", AllowedIdentifiers: []personenrichment.IdentifierClass{
			personenrichment.IdentifierPublicProfileURL, personenrichment.IdentifierCurrentCompany,
			personenrichment.IdentifierPhone, personenrichment.IdentifierEmail, personenrichment.IdentifierName,
		}, Targets: []personfacts.TargetDescriptor{target},
	}

	request, hashes, err := personenrichment.BuildRequest(input, profile)
	requirements.NoError(err)
	checks.Equal(personenrichment.Identity{
		Name: "chosen primary", Email: "chosen@example.com", Phone: "+14155550123",
		CurrentCompany: "acme labs", PublicProfileURLs: []string{
			"https://example.com/a", "https://example.com/b",
		},
	}, request.Identity)

	reorderedInput := input
	reorderedInput.Names = slices.Clone(input.Names)
	reorderedInput.Emails = slices.Clone(input.Emails)
	reorderedInput.Phones = slices.Clone(input.Phones)
	reorderedInput.CurrentCompanies = slices.Clone(input.CurrentCompanies)
	reorderedInput.PublicProfileURLs = slices.Clone(input.PublicProfileURLs)
	slices.Reverse(reorderedInput.Names)
	slices.Reverse(reorderedInput.Emails)
	slices.Reverse(reorderedInput.Phones)
	slices.Reverse(reorderedInput.CurrentCompanies)
	slices.Reverse(reorderedInput.PublicProfileURLs)
	reorderedProfile := profile
	reorderedProfile.AllowedIdentifiers = slices.Clone(profile.AllowedIdentifiers)
	slices.Reverse(reorderedProfile.AllowedIdentifiers)

	reorderedRequest, reorderedHashes, err := personenrichment.BuildRequest(reorderedInput, reorderedProfile)
	requirements.NoError(err)
	checks.Equal(request, reorderedRequest)
	checks.Equal(hashes, reorderedHashes)
}

func TestBuildRequestRejectsNoEligibleIdentity(t *testing.T) {
	target := requestTarget("attribute:bio", false)
	_, _, err := personenrichment.BuildRequest(personenrichment.RequestInput{
		PersonID: 1,
		Emails:   []personenrichment.IdentityCandidate{{StableID: 1, Value: " "}},
		Catalog:  personfacts.Catalog{Targets: []personfacts.TargetDescriptor{target}},
		Trigger:  personenrichment.Trigger{Kind: personenrichment.TriggerTracked, Generation: "tracked:1"},
	}, personenrichment.ProviderProfile{
		Fingerprint: "profile", AllowedIdentifiers: []personenrichment.IdentifierClass{personenrichment.IdentifierEmail},
		Targets: []personfacts.TargetDescriptor{target},
	})
	require.ErrorContains(t, err, "eligible identity")
}

func TestBuildRequestEnforcesExaModeIdentityRequirements(t *testing.T) {
	target := requestTarget("attribute:bio", false)
	base := personenrichment.RequestInput{
		PersonID:          1,
		Names:             []personenrichment.IdentityCandidate{{StableID: 1, Value: "Alice Example"}},
		Emails:            []personenrichment.IdentityCandidate{{StableID: 2, Value: "alice@example.com"}},
		CurrentCompanies:  []personenrichment.IdentityCandidate{{StableID: 3, Value: "Example Labs"}},
		PublicProfileURLs: []personenrichment.IdentityCandidate{{StableID: 4, Value: "https://example.com/alice"}},
		Catalog:           personfacts.Catalog{Targets: []personfacts.TargetDescriptor{target}},
		Trigger:           personenrichment.Trigger{Kind: personenrichment.TriggerTracked, Generation: "tracked:1"},
	}
	tests := []struct {
		name    string
		mode    string
		allowed []personenrichment.IdentifierClass
		wantErr string
	}{
		{name: "people rejects email only", mode: "people",
			allowed: []personenrichment.IdentifierClass{personenrichment.IdentifierEmail},
			wantErr: "public profile URL or name and current company"},
		{name: "people accepts name and company", mode: "people",
			allowed: []personenrichment.IdentifierClass{
				personenrichment.IdentifierName, personenrichment.IdentifierCurrentCompany,
			}},
		{name: "people accepts public profile URL", mode: "people",
			allowed: []personenrichment.IdentifierClass{personenrichment.IdentifierPublicProfileURL}},
		{name: "deep rejects name and company", mode: "deep",
			allowed: []personenrichment.IdentifierClass{
				personenrichment.IdentifierName, personenrichment.IdentifierCurrentCompany,
			}, wantErr: "public profile URL"},
		{name: "deep reasoning accepts public profile URL", mode: "deep-reasoning",
			allowed: []personenrichment.IdentifierClass{personenrichment.IdentifierPublicProfileURL}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			_, _, err := personenrichment.BuildRequest(base, personenrichment.ProviderProfile{
				Kind: personenrichment.ProviderExa, Mode: test.mode, Fingerprint: "profile",
				AllowedIdentifiers: test.allowed, Targets: []personfacts.TargetDescriptor{target},
			})
			if test.wantErr != "" {
				require.ErrorContains(t, err, test.wantErr)
				return
			}
			require.NoError(t, err)
		})
	}
}

func TestBuildRequestSkipsUnsafeExaProfileURL(t *testing.T) {
	target := requestTarget("attribute:bio", false)
	for _, mode := range []string{"people", "deep"} {
		t.Run(mode, func(t *testing.T) {
			request, _, err := personenrichment.BuildRequest(personenrichment.RequestInput{
				PersonID: 1,
				PublicProfileURLs: []personenrichment.IdentityCandidate{
					{StableID: 1, Value: "http://example.com/alice"},
					{StableID: 2, Value: "https://github.com/alice"},
				},
				Catalog: personfacts.Catalog{Targets: []personfacts.TargetDescriptor{target}},
				Trigger: personenrichment.Trigger{Kind: personenrichment.TriggerTracked, Generation: "tracked:1"},
			}, personenrichment.ProviderProfile{
				Kind: personenrichment.ProviderExa, Mode: mode, Fingerprint: "profile",
				AllowedIdentifiers: []personenrichment.IdentifierClass{personenrichment.IdentifierPublicProfileURL},
				Targets:            []personfacts.TargetDescriptor{target},
			})
			require.NoError(t, err)
			assert.Equal(t, []string{"https://github.com/alice"}, request.Identity.PublicProfileURLs)
		})
	}
}

func TestBuildRequestRejectsUnsafeExaProfileURL(t *testing.T) {
	target := requestTarget("attribute:bio", false)
	_, _, err := personenrichment.BuildRequest(personenrichment.RequestInput{
		PersonID:          1,
		PublicProfileURLs: []personenrichment.IdentityCandidate{{StableID: 1, Value: "http://example.com/alice"}},
		Catalog:           personfacts.Catalog{Targets: []personfacts.TargetDescriptor{target}},
		Trigger:           personenrichment.Trigger{Kind: personenrichment.TriggerTracked, Generation: "tracked:1"},
	}, personenrichment.ProviderProfile{
		Kind: personenrichment.ProviderExa, Mode: "people", Fingerprint: "profile",
		AllowedIdentifiers: []personenrichment.IdentifierClass{personenrichment.IdentifierPublicProfileURL},
		Targets:            []personfacts.TargetDescriptor{target},
	})
	require.ErrorContains(t, err, "public profile URL or name and current company")
}

func TestBuildRequestUsesNameAndCompanyWhenExaProfileURLIsUnsafe(t *testing.T) {
	target := requestTarget("attribute:bio", false)
	request, _, err := personenrichment.BuildRequest(personenrichment.RequestInput{
		PersonID:          1,
		Names:             []personenrichment.IdentityCandidate{{StableID: 1, Value: "Alice Example"}},
		CurrentCompanies:  []personenrichment.IdentityCandidate{{StableID: 2, Value: "Example Labs"}},
		PublicProfileURLs: []personenrichment.IdentityCandidate{{StableID: 3, Value: "http://example.com/alice"}},
		Catalog:           personfacts.Catalog{Targets: []personfacts.TargetDescriptor{target}},
		Trigger:           personenrichment.Trigger{Kind: personenrichment.TriggerTracked, Generation: "tracked:1"},
	}, personenrichment.ProviderProfile{
		Kind: personenrichment.ProviderExa, Mode: "people", Fingerprint: "profile",
		AllowedIdentifiers: []personenrichment.IdentifierClass{personenrichment.IdentifierName, personenrichment.IdentifierCurrentCompany, personenrichment.IdentifierPublicProfileURL},
		Targets:            []personfacts.TargetDescriptor{target},
	})
	require.NoError(t, err)
	assert.Empty(t, request.Identity.PublicProfileURLs)
	assert.Equal(t, "alice example", request.Identity.Name)
	assert.Equal(t, "example labs", request.Identity.CurrentCompany)
}

func TestBuildRequestOmitsIncompleteOptionalNamePairWhenExaUsesProfileURL(t *testing.T) {
	checks := assert.New(t)
	requirements := require.New(t)
	target := requestTarget("attribute:bio", false)
	request, _, err := personenrichment.BuildRequest(personenrichment.RequestInput{
		PersonID:          1,
		Names:             []personenrichment.IdentityCandidate{{StableID: 1, Value: "Alice Example"}},
		PublicProfileURLs: []personenrichment.IdentityCandidate{{StableID: 2, Value: "https://example.com/alice"}},
		Catalog:           personfacts.Catalog{Targets: []personfacts.TargetDescriptor{target}},
		Trigger:           personenrichment.Trigger{Kind: personenrichment.TriggerTracked, Generation: "tracked:1"},
	}, personenrichment.ProviderProfile{
		Kind: personenrichment.ProviderExa, Mode: "people", Fingerprint: "profile",
		AllowedIdentifiers: []personenrichment.IdentifierClass{
			personenrichment.IdentifierName, personenrichment.IdentifierCurrentCompany,
			personenrichment.IdentifierPublicProfileURL,
		}, Targets: []personfacts.TargetDescriptor{target},
	})
	requirements.NoError(err)
	checks.Empty(request.Identity.Name)
	checks.Empty(request.Identity.CurrentCompany)
	checks.Equal([]string{"https://example.com/alice"}, request.Identity.PublicProfileURLs)
}

func TestBuildRequestEnforcesSixtyfourSuppressionBoundIdentity(t *testing.T) {
	target := requestTarget("attribute:bio", false)
	base := personenrichment.RequestInput{
		PersonID:          1,
		Names:             []personenrichment.IdentityCandidate{{StableID: 1, Value: "Alice Example"}},
		Emails:            []personenrichment.IdentityCandidate{{StableID: 2, Value: "alice@example.com"}},
		Phones:            []personenrichment.IdentityCandidate{{StableID: 3, Value: "+14155550123"}},
		CurrentCompanies:  []personenrichment.IdentityCandidate{{StableID: 4, Value: "Example Labs"}},
		PublicProfileURLs: []personenrichment.IdentityCandidate{{StableID: 5, Value: "https://example.com/alice"}},
		Catalog:           personfacts.Catalog{Targets: []personfacts.TargetDescriptor{target}},
		Trigger:           personenrichment.Trigger{Kind: personenrichment.TriggerTracked, Generation: "tracked:1"},
	}
	tests := []struct {
		name    string
		allowed []personenrichment.IdentifierClass
		wantErr string
	}{
		{name: "rejects profile URL only", allowed: []personenrichment.IdentifierClass{
			personenrichment.IdentifierPublicProfileURL,
		}, wantErr: "sixtyfour"},
		{name: "rejects name only", allowed: []personenrichment.IdentifierClass{
			personenrichment.IdentifierName,
		}, wantErr: "name and current company"},
		{name: "rejects company only", allowed: []personenrichment.IdentifierClass{
			personenrichment.IdentifierCurrentCompany,
		}, wantErr: "name and current company"},
		{name: "rejects email without verifiable response binding", allowed: []personenrichment.IdentifierClass{
			personenrichment.IdentifierEmail,
		}, wantErr: "name and current company"},
		{name: "rejects phone without verifiable response binding", allowed: []personenrichment.IdentifierClass{
			personenrichment.IdentifierPhone,
		}, wantErr: "name and current company"},
		{name: "accepts name and company", allowed: []personenrichment.IdentifierClass{
			personenrichment.IdentifierName, personenrichment.IdentifierCurrentCompany,
		}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			_, _, err := personenrichment.BuildRequest(base, personenrichment.ProviderProfile{
				Kind: personenrichment.ProviderSixtyfour, Fingerprint: "profile",
				AllowedIdentifiers: test.allowed, Targets: []personfacts.TargetDescriptor{target},
			})
			if test.wantErr != "" {
				require.ErrorContains(t, err, test.wantErr)
				return
			}
			require.NoError(t, err)
		})
	}
}

func TestBuildRequestRejectsSensitiveOrStaleTargetDescriptors(t *testing.T) {
	sensitive := requestTarget("attribute:sensitive", true)
	baseInput := personenrichment.RequestInput{
		PersonID: 1, Names: []personenrichment.IdentityCandidate{{StableID: 1, Value: "Alice Example"}},
		Catalog: personfacts.Catalog{Targets: []personfacts.TargetDescriptor{sensitive}},
		Trigger: personenrichment.Trigger{Kind: personenrichment.TriggerTracked, Generation: "tracked:1"},
	}
	profile := personenrichment.ProviderProfile{
		Fingerprint: "profile", AllowedIdentifiers: []personenrichment.IdentifierClass{personenrichment.IdentifierName},
		Targets: []personfacts.TargetDescriptor{sensitive},
	}
	_, _, err := personenrichment.BuildRequest(baseInput, profile)
	require.ErrorContains(t, err, "sensitive")

	profile.AllowSensitiveTargets = true
	staleInput := baseInput
	staleInput.Catalog.Targets = slices.Clone(baseInput.Catalog.Targets)
	staleInput.Catalog.Targets[0].Description = "Changed current descriptor"
	_, _, err = personenrichment.BuildRequest(staleInput, profile)
	require.ErrorContains(t, err, "descriptor")
}

func TestBuildRequestUsesOnlyExactProfileTargetScope(t *testing.T) {
	bio := requestTarget("attribute:bio", false)
	timezone := requestTarget("attribute:timezone", false)
	input := personenrichment.RequestInput{
		PersonID: 1, Names: []personenrichment.IdentityCandidate{{StableID: 1, Value: "Alice Example"}},
		Catalog: personfacts.Catalog{Targets: []personfacts.TargetDescriptor{timezone, bio}},
		Trigger: personenrichment.Trigger{Kind: personenrichment.TriggerTracked, Generation: "tracked:1"},
	}
	request, _, err := personenrichment.BuildRequest(input, personenrichment.ProviderProfile{
		Fingerprint: "profile", AllowedIdentifiers: []personenrichment.IdentifierClass{personenrichment.IdentifierName},
		Targets: []personfacts.TargetDescriptor{bio},
	})
	require.NoError(t, err)
	assert.Equal(t, []personfacts.TargetDescriptor{bio}, request.Targets)
}

func TestPayloadHashAndRequestHashAreCanonicalAndTriggerScoped(t *testing.T) {
	checks := assert.New(t)
	requirements := require.New(t)
	targetA := requestTarget("attribute:bio", false)
	targetB := requestTarget("attribute:timezone", false)
	identity := personenrichment.Identity{
		Email: "alice@example.com", PublicProfileURLs: []string{"https://example.com/a", "https://example.com/b"},
	}
	payload, err := personenrichment.PayloadHash("profile", identity, []personfacts.TargetDescriptor{targetB, targetA})
	requirements.NoError(err)
	reorderedPayload, err := personenrichment.PayloadHash("profile", personenrichment.Identity{
		Email: "alice@example.com", PublicProfileURLs: []string{"https://example.com/b", "https://example.com/a"},
	}, []personfacts.TargetDescriptor{targetA, targetB})
	requirements.NoError(err)
	checks.Equal(payload, reorderedPayload)

	first, err := personenrichment.RequestHash(41, payload, personenrichment.Trigger{
		Kind: personenrichment.TriggerRefresh, Generation: "2026-08-23T00:00:00Z/24h",
	})
	requirements.NoError(err)
	retry, err := personenrichment.RequestHash(41, payload, personenrichment.Trigger{
		Kind: personenrichment.TriggerRefresh, Generation: "2026-08-23T00:00:00Z/24h",
	})
	requirements.NoError(err)
	later, err := personenrichment.RequestHash(41, payload, personenrichment.Trigger{
		Kind: personenrichment.TriggerRefresh, Generation: "2026-08-24T00:00:00Z/24h",
	})
	requirements.NoError(err)
	checks.Equal(first, retry)
	checks.NotEqual(first, later)
}

func TestRequestHashRequiresLocalPersonPayloadAndTriggerGeneration(t *testing.T) {
	tests := []struct {
		name      string
		personID  int64
		payload   string
		trigger   personenrichment.Trigger
		wantError string
	}{
		{name: "person", payload: strings.Repeat("a", 64), trigger: personenrichment.Trigger{Kind: personenrichment.TriggerManual, Generation: "operator-key"}, wantError: "person"},
		{name: "payload", personID: 1, payload: "", trigger: personenrichment.Trigger{Kind: personenrichment.TriggerManual, Generation: "operator-key"}, wantError: "payload"},
		{name: "kind", personID: 1, payload: strings.Repeat("a", 64), trigger: personenrichment.Trigger{Generation: "operator-key"}, wantError: "trigger kind"},
		{name: "generation", personID: 1, payload: strings.Repeat("a", 64), trigger: personenrichment.Trigger{Kind: personenrichment.TriggerManual}, wantError: "generation"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			_, err := personenrichment.RequestHash(test.personID, test.payload, test.trigger)
			require.ErrorContains(t, err, test.wantError)
		})
	}
}

func TestAssessIdentityAcceptsOnlyExactStrongEvidenceOrNameCompanyThreshold(t *testing.T) {
	request := personenrichment.Request{Identity: personenrichment.Identity{
		Name: "alice example", Email: "alice@example.com", Phone: "+14155550123",
		CurrentCompany: "acme labs", PublicProfileURLs: []string{"https://example.com/alice"},
	}}
	tests := []struct {
		name     string
		result   personenrichment.Result
		verified []personenrichment.ProviderPersonID
		want     personenrichment.IdentityAssessment
	}{
		{
			name:     "previously verified opaque provider ID exact bytes",
			result:   personenrichment.Result{ProviderPersonIDs: []personenrichment.ProviderPersonID{{ID: " Provider/AbC "}}},
			verified: []personenrichment.ProviderPersonID{{ID: "Provider/AbC"}},
			want:     personenrichment.IdentityAssessment{Accepted: true, Score: 1000, Reason: "verified_provider_person_id"},
		},
		{
			name:   "strong email exact after normalization",
			result: personenrichment.Result{IdentityMatches: []personenrichment.IdentityMatch{{Class: personenrichment.IdentifierEmail, Value: " ALICE@EXAMPLE.COM ", Confidence: 200}}},
			want:   personenrichment.IdentityAssessment{Accepted: true, Score: 1000, Reason: "strong_identifier_match", MatchedClasses: []personenrichment.IdentifierClass{personenrichment.IdentifierEmail}},
		},
		{
			name: "name company composite at threshold",
			result: personenrichment.Result{IdentityConfidence: 900, IdentityMatches: []personenrichment.IdentityMatch{
				{Class: personenrichment.IdentifierCurrentCompany, Value: " ACME  LABS "},
				{Class: personenrichment.IdentifierName, Value: "Alice Example"},
			}},
			want: personenrichment.IdentityAssessment{Accepted: true, Score: 900, Reason: "name_company_match", MatchedClasses: []personenrichment.IdentifierClass{personenrichment.IdentifierName, personenrichment.IdentifierCurrentCompany}},
		},
		{
			name:     "provider ID case mismatch",
			result:   personenrichment.Result{ProviderPersonIDs: []personenrichment.ProviderPersonID{{ID: "provider/abc"}}},
			verified: []personenrichment.ProviderPersonID{{ID: "Provider/AbC"}},
			want:     personenrichment.IdentityAssessment{Reason: "identity_not_verified"},
		},
		{
			name:   "name alone",
			result: personenrichment.Result{IdentityConfidence: 1000, IdentityMatches: []personenrichment.IdentityMatch{{Class: personenrichment.IdentifierName, Value: "alice example"}}},
			want:   personenrichment.IdentityAssessment{Reason: "identity_not_verified"},
		},
		{
			name:   "company alone",
			result: personenrichment.Result{IdentityConfidence: 1000, IdentityMatches: []personenrichment.IdentityMatch{{Class: personenrichment.IdentifierCurrentCompany, Value: "acme labs"}}},
			want:   personenrichment.IdentityAssessment{Reason: "identity_not_verified"},
		},
		{
			name:   "confidence alone",
			result: personenrichment.Result{IdentityConfidence: 1000},
			want:   personenrichment.IdentityAssessment{Reason: "identity_not_verified"},
		},
		{
			name: "name company below threshold",
			result: personenrichment.Result{IdentityConfidence: 899, IdentityMatches: []personenrichment.IdentityMatch{
				{Class: personenrichment.IdentifierName, Value: "alice example"},
				{Class: personenrichment.IdentifierCurrentCompany, Value: "acme labs"},
			}},
			want: personenrichment.IdentityAssessment{Reason: "identity_not_verified"},
		},
		{
			name:   "strong identifier differs",
			result: personenrichment.Result{IdentityConfidence: 1000, IdentityMatches: []personenrichment.IdentityMatch{{Class: personenrichment.IdentifierPhone, Value: "+14155559999"}}},
			want:   personenrichment.IdentityAssessment{Reason: "identity_not_verified"},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got := personenrichment.AssessIdentity(request, test.result, test.verified)
			assert.Equal(t, test.want, got)
		})
	}
}

func TestAssessIdentityIsStableUnderReturnedMatchReordering(t *testing.T) {
	request := personenrichment.Request{Identity: personenrichment.Identity{
		Name: "alice example", CurrentCompany: "acme labs",
	}}
	matches := []personenrichment.IdentityMatch{
		{Class: personenrichment.IdentifierName, Value: "alice example"},
		{Class: personenrichment.IdentifierName, Value: "different person"},
		{Class: personenrichment.IdentifierCurrentCompany, Value: "different company"},
		{Class: personenrichment.IdentifierCurrentCompany, Value: "acme labs"},
	}
	want := personenrichment.IdentityAssessment{
		Accepted: true, Score: 900, Reason: "name_company_match",
		MatchedClasses: []personenrichment.IdentifierClass{
			personenrichment.IdentifierName, personenrichment.IdentifierCurrentCompany,
		},
	}

	forward := personenrichment.AssessIdentity(request, personenrichment.Result{
		IdentityConfidence: 900, IdentityMatches: matches,
	}, nil)
	slices.Reverse(matches)
	reversed := personenrichment.AssessIdentity(request, personenrichment.Result{
		IdentityConfidence: 900, IdentityMatches: matches,
	}, nil)
	assert.Equal(t, want, forward)
	assert.Equal(t, want, reversed)
}

func TestAssessIdentityDoesNotConflateEscapedSlashWithPathSeparator(t *testing.T) {
	request := personenrichment.Request{Identity: personenrichment.Identity{
		PublicProfileURLs: []string{"https://example.com/people/alice%2Fexample"},
	}}

	exact := personenrichment.AssessIdentity(request, personenrichment.Result{
		IdentityMatches: []personenrichment.IdentityMatch{{
			Class: personenrichment.IdentifierPublicProfileURL,
			Value: "https://example.com/people/alice%2fexample",
		}},
	}, nil)
	assert.Equal(t, personenrichment.IdentityAssessment{
		Accepted: true, Score: 1000, Reason: "strong_identifier_match",
		MatchedClasses: []personenrichment.IdentifierClass{personenrichment.IdentifierPublicProfileURL},
	}, exact)

	separator := personenrichment.AssessIdentity(request, personenrichment.Result{
		IdentityMatches: []personenrichment.IdentityMatch{{
			Class: personenrichment.IdentifierPublicProfileURL,
			Value: "https://example.com/people/alice/example",
		}},
	}, nil)
	assert.Equal(t, personenrichment.IdentityAssessment{Reason: "identity_not_verified"}, separator)
}

func requestTarget(key string, sensitive bool) personfacts.TargetDescriptor {
	slug := strings.TrimPrefix(key, "attribute:")
	return personfacts.TargetDescriptor{
		Kind: personfacts.TargetAttribute, Key: key,
		Revision:    "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		UniversalID: key, Slug: slug, Description: "Public " + slug,
		ValueType: personfacts.ValueText, Cardinality: personfacts.CardinalitySingle,
		Choices: []personfacts.ChoiceDescriptor{}, Fields: []personfacts.FieldDescriptor{}, Sensitive: sensitive,
	}
}

func requestTime(day int) time.Time {
	return time.Date(2026, 8, day, 0, 0, 0, 0, time.UTC)
}

func TestBuildRequestKeepsExaPeopleHashesAfterDescriptionEdit(t *testing.T) {
	bio := requestTarget("attribute:bio", false)
	var err error
	bio.Revision, err = personfacts.DescriptorRevision(bio)
	require.NoError(t, err)
	profile := personenrichment.ProviderProfile{
		Kind: personenrichment.ProviderExa, Mode: "people", Fingerprint: "profile",
		AllowedIdentifiers: []personenrichment.IdentifierClass{personenrichment.IdentifierPublicProfileURL},
		Targets:            []personfacts.TargetDescriptor{bio},
	}
	input := personenrichment.RequestInput{
		PersonID: 1, PublicProfileURLs: []personenrichment.IdentityCandidate{{StableID: 1, Value: "https://example.com/alice"}},
		Catalog: personfacts.Catalog{Targets: []personfacts.TargetDescriptor{bio}},
		Trigger: personenrichment.Trigger{Kind: personenrichment.TriggerTracked, Generation: "tracked:1"},
	}
	_, before, err := personenrichment.BuildRequest(input, profile)
	require.NoError(t, err)
	bio.Description = "Edited biography"
	bio.Revision, err = personfacts.DescriptorRevision(bio)
	require.NoError(t, err)
	input.Catalog.Targets[0] = bio
	request, after, err := personenrichment.BuildRequest(input, profile)
	require.NoError(t, err)
	assert.Equal(t, before, after)
	assert.Equal(t, []personfacts.TargetDescriptor{bio}, request.Targets)
}

func TestBuildRequestOmitsEmailAndPhoneDisplayNamesUnlessAllowed(t *testing.T) {
	bio := requestTarget("attribute:bio", false)
	baseProfile := func(allowed ...personenrichment.IdentifierClass) personenrichment.ProviderProfile {
		return personenrichment.ProviderProfile{
			Kind: personenrichment.ProviderExa, Mode: "people", Fingerprint: "profile",
			AllowedIdentifiers: allowed, Targets: []personfacts.TargetDescriptor{bio},
		}
	}
	baseInput := func(names ...personenrichment.IdentityCandidate) personenrichment.RequestInput {
		return personenrichment.RequestInput{
			PersonID:         1,
			Names:            names,
			CurrentCompanies: []personenrichment.IdentityCandidate{{StableID: 10, Value: "Example Labs"}},
			Catalog:          personfacts.Catalog{Targets: []personfacts.TargetDescriptor{bio}},
			Trigger:          personenrichment.Trigger{Kind: personenrichment.TriggerTracked, Generation: "tracked:1"},
		}
	}

	nameAndCompany := baseProfile(personenrichment.IdentifierName, personenrichment.IdentifierCurrentCompany)
	for _, disallowed := range []string{
		"+1 202-555-0100",
		"(202) 555-0100",
		"2025550100",
		"tel:+12025550100",
		"Alex (415) 555-0123",
		"Alex (+1 202-555-0100)",
		"Alex +1\u00a0202\u00a0555\u00a00100",
		"Alex +1\u2011202\u2011555\u20110100",
		"Alex 202\u2013555\u20130100",
		"alex@example.com",
		"Alex Example <alex@example.com>",
		"mailto:alex@example.com",
		"Alex (alex@example.com)",
		"Alex alex@example.test.",
		"Alex alex\uff20example.test",
		"Alex o'connor@example.test",
		"Alex 202-555-0100 — 202-555-0101",
		"Alex 202-555-0100—202-555-0101",
		"Alex 202—555—0100—202—555—0101",
		"Alex 202—555—0100—202-555-0101",
		"Alex 202—555—0100",
		"Alex 202-555-0100 - 202-555-0101",
		"Alex 202-555-0100 202-555-0101",
		"Alex 2025550100—2025550101",
		"Alex +44 20 7946-01-23",
		"Alex +44 20 2026-01-23",
		"Alex +44-20-2026-01-23",
		"Alex +44 20 7946 0958 2026-05-01",
		"Alex 2026-05-01 +44 20 7946 0958—+44 20 7946 0959",
		"Alex 2026-05-01 +44 20 2026-01-23",
		"Alex 202-555-0100 — 12:30",
		"Alex 202-555-0100 (12:30)",
		"Alex 202-555-0100: mobile",
		"Alex +12025550100: work",
		"Alex +44 20 7946 0958: work",
		"Alex +44 20 7946 0958—+44 20 7946 0959",
		"Alex +44 20 7946 0958–+44 20 7946 0959",
		"2025550100–202-555-0101",
	} {
		t.Run("disallowed/"+disallowed, func(t *testing.T) {
			_, _, err := personenrichment.BuildRequest(
				baseInput(personenrichment.IdentityCandidate{StableID: 1, Value: disallowed, Primary: true}),
				nameAndCompany,
			)
			require.ErrorContains(t, err, "eligible identity")
		})
	}

	t.Run("falls back to real name candidate", func(t *testing.T) {
		request, _, err := personenrichment.BuildRequest(
			baseInput(
				personenrichment.IdentityCandidate{StableID: 1, Value: "+1 202-555-0100", Primary: true},
				personenrichment.IdentityCandidate{StableID: 2, Value: "alex@example.com", Primary: true},
				personenrichment.IdentityCandidate{StableID: 3, Value: "Alex Example"},
			),
			nameAndCompany,
		)
		require.NoError(t, err)
		assert.Equal(t, "alex example", request.Identity.Name)
	})

	for _, allowedName := range []string{
		"Alex-Marie O'Connor",
		"Alex 2026",
		"Alex 2026-05-01",
		"Alex 2026-05-01 — 2026-05-02",
		"Alex 2026-05-01–2026-05-02",
		"Alex 2026-05-01 — 12:30",
		"Alex 2026-05-01 - 2026-05-02",
		"Alex 2026-05-01 12:30",
		"Alex 2026-05-01 (12:30)",
		"Alex (work) 2026-05-01",
		"X5551234567",
	} {
		t.Run("ordinary/"+allowedName, func(t *testing.T) {
			request, _, err := personenrichment.BuildRequest(
				baseInput(personenrichment.IdentityCandidate{StableID: 1, Value: allowedName, Primary: true}),
				nameAndCompany,
			)
			require.NoError(t, err)
			assert.NotEmpty(t, request.Identity.Name)
		})
	}

	t.Run("phone name allowed when phone identifier is allowed", func(t *testing.T) {
		request, _, err := personenrichment.BuildRequest(
			baseInput(personenrichment.IdentityCandidate{StableID: 1, Value: "+1 202-555-0100", Primary: true}),
			baseProfile(personenrichment.IdentifierName, personenrichment.IdentifierCurrentCompany, personenrichment.IdentifierPhone),
		)
		require.NoError(t, err)
		assert.Equal(t, "+1 202-555-0100", request.Identity.Name)
	})

	t.Run("email name allowed when email identifier is allowed", func(t *testing.T) {
		request, _, err := personenrichment.BuildRequest(
			baseInput(personenrichment.IdentityCandidate{StableID: 1, Value: "alex@example.com", Primary: true}),
			baseProfile(personenrichment.IdentifierName, personenrichment.IdentifierCurrentCompany, personenrichment.IdentifierEmail),
		)
		require.NoError(t, err)
		assert.Equal(t, "alex@example.com", request.Identity.Name)
	})

	t.Run("extracts apostrophe email and nonbreaking hyphen phone intact", func(t *testing.T) {
		assert.Equal(t, []string{"o'connor@example.test"},
			personenrichment.ExtractEmbeddedEmails("Alex 'o'connor@example.test'"))
		assert.Equal(t, []string{"+12025550100"},
			personenrichment.ExtractEmbeddedPhones("Alex +1\u2011202\u2011555\u20110100"))
		assert.Equal(t, []string{"+12025550100", "+12025550101"},
			personenrichment.ExtractEmbeddedPhones("Alex 202-555-0100 — 202-555-0101"))
		assert.Equal(t, []string{"+12025550100", "+12025550101"},
			personenrichment.ExtractEmbeddedPhones("Alex 202-555-0100—202-555-0101"))
		assert.Equal(t, []string{"+12025550100"},
			personenrichment.ExtractEmbeddedPhones("Alex 202—555—0100"))
		assert.Equal(t, []string{"+12025550100", "+12025550101"},
			personenrichment.ExtractEmbeddedPhones("Alex 202—555—0100—202—555—0101"))
		assert.Equal(t, []string{"+12025550100", "+12025550101"},
			personenrichment.ExtractEmbeddedPhones("Alex 202—555—0100—202-555-0101"))
		assert.Empty(t, personenrichment.ExtractEmbeddedPhones("Alex 2026-05-01 — 12:30"))
		assert.Empty(t, personenrichment.ExtractEmbeddedPhones("Alex 2026-05-01–2026-05-02"))
		assert.Equal(t, []string{"+12025550100", "+12025550101"},
			personenrichment.ExtractEmbeddedPhones("Alex 202-555-0100 - 202-555-0101"))
		assert.Equal(t, []string{"+12025550100", "+12025550101"},
			personenrichment.ExtractEmbeddedPhones("Alex 2025550100—2025550101"))
		assert.Equal(t, []string{"+442079460123"},
			personenrichment.ExtractEmbeddedPhones("Alex +44 20 7946-01-23"))
		assert.Equal(t, []string{"+442020260123"},
			personenrichment.ExtractEmbeddedPhones("Alex +44 20 2026-01-23"))
		assert.Equal(t, []string{"+442020260123"},
			personenrichment.ExtractEmbeddedPhones("Alex +44-20-2026-01-23"))
		assert.Equal(t, []string{"+442079460958"},
			personenrichment.ExtractEmbeddedPhones("Alex +44 20 7946 0958 2026-05-01"))
		assert.Equal(t, []string{"+442079460958", "+442079460959"},
			personenrichment.ExtractEmbeddedPhones("Alex 2026-05-01 +44 20 7946 0958—+44 20 7946 0959"))
		assert.Equal(t, []string{"+442020260123"},
			personenrichment.ExtractEmbeddedPhones("Alex 2026-05-01 +44 20 2026-01-23"))
		assert.Equal(t, []string{"+12025550100"},
			personenrichment.ExtractEmbeddedPhones("Alex 202-555-0100 — 12:30"))
		assert.Equal(t, []string{"+12025550100"},
			personenrichment.ExtractEmbeddedPhones("Alex 202-555-0100 (12:30)"))
		assert.Empty(t, personenrichment.ExtractEmbeddedPhones("Alex 2026-05-01 (12:30)"))
		assert.Equal(t, []string{"+12025550100"},
			personenrichment.ExtractEmbeddedPhones("Alex 202-555-0100: mobile"))
		assert.Equal(t, []string{"+12025550100"},
			personenrichment.ExtractEmbeddedPhones("Alex +12025550100: work"))
		assert.Equal(t, []string{"+442079460958"},
			personenrichment.ExtractEmbeddedPhones("Alex +44 20 7946 0958: work"))
		assert.Empty(t, personenrichment.ExtractEmbeddedPhones("Alex 2026-05-01 12:30"))
		assert.Equal(t, []string{"+442079460958", "+442079460959"},
			personenrichment.ExtractEmbeddedPhones("Alex +44 20 7946 0958—+44 20 7946 0959"))
		assert.Equal(t, []string{"+442079460958", "+442079460959"},
			personenrichment.ExtractEmbeddedPhones("Alex +44 20 7946 0958–+44 20 7946 0959"))
		assert.Equal(t, []string{"+12025550100", "+12025550101"},
			personenrichment.ExtractEmbeddedPhones("2025550100–202-555-0101"))
		assert.Equal(t, []string{"+442025550100"},
			personenrichment.ExtractEmbeddedPhones("Alex +44—2025550100"))
		assert.Empty(t, personenrichment.ExtractEmbeddedPhones("Alex (work) 2026-05-01"))
	})
}
