package api

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestPersonBriefGenerateIsNotBoundedByTheStandardRequestTimeout(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	assert.True(isLongDaemonRequest("/api/v1/people/42/brief/generate"),
		"a manual brief runs a provider call and must not be cut off at the request timeout")
	assert.False(isLongDaemonRequest("/api/v1/people/42/brief"))
	assert.False(isLongDaemonRequest("/api/v1/people/abc/brief/generate"))
	// The prefix and the suffix are the same length, so this path matches both
	// while being shorter than the two together. It reaches the predicate from
	// any unauthenticated request, ahead of routing and auth.
	assert.False(isLongDaemonRequest("/api/v1/people/brief/generate"))
	assert.False(isLongDaemonRequest("/brief/generate"))
	assert.False(isLongDaemonRequest("/api/v1/people/"))
	assert.False(isLongDaemonRequest(""))
}

func TestPersonBriefOpenAPIContract(t *testing.T) {
	t.Parallel()
	assertions := assert.New(t)
	requirements := require.New(t)
	document := OpenAPIDocument()

	brief := document.Paths["/api/v1/people/{id}/brief"]
	requirements.NotNil(brief)
	requirements.NotNil(brief.Get)
	assertions.Equal("getPersonBrief", brief.Get.OperationID)

	versions := document.Paths["/api/v1/people/{id}/brief/versions"]
	requirements.NotNil(versions)
	requirements.NotNil(versions.Get)
	assertions.Equal("listPersonBriefVersions", versions.Get.OperationID)

	reject := document.Paths["/api/v1/people/{id}/brief/reject"]
	requirements.NotNil(reject)
	requirements.NotNil(reject.Post)
	assertions.Equal("rejectPersonBrief", reject.Post.OperationID)

	generate := document.Paths["/api/v1/people/{id}/brief/generate"]
	requirements.NotNil(generate)
	requirements.NotNil(generate.Post)
	assertions.Equal("generatePersonBrief", generate.Post.OperationID)

	enrollment := document.Paths["/api/v1/people/{id}/brief-enrollment"]
	requirements.NotNil(enrollment)
	requirements.NotNil(enrollment.Get)
	requirements.NotNil(enrollment.Put)
	assertions.Equal("getPersonBriefEnrollment", enrollment.Get.OperationID)
	assertions.Equal("setPersonBriefEnrollment", enrollment.Put.OperationID)

	// The handlers accept an absent reason and an absent track, so the schema
	// generated clients are built from must not demand either.
	schemas := document.Components.Schemas.Map()
	rejectBody := schemas["RejectPersonBriefRequest"]
	requirements.NotNil(rejectBody)
	assertions.Contains(rejectBody.Properties, "reason")
	assertions.NotContains(rejectBody.Required, "reason")
	assertions.Contains(rejectBody.Properties, "version")
	assertions.NotContains(rejectBody.Required, "version")
	enrollmentBody := schemas["PutPersonBriefEnrollmentRequest"]
	requirements.NotNil(enrollmentBody)
	assertions.Equal([]string{"enrolled"}, enrollmentBody.Required)
	assertions.Contains(enrollmentBody.Properties, "track")

	// The join key is part of the contract generated clients are built from.
	briefSchema := schemas["PersonBrief"]
	requirements.NotNil(briefSchema)
	assertions.Contains(briefSchema.Properties, "renderer_policy")
	sentenceSchema := schemas["PersonBriefSentence"]
	requirements.NotNil(sentenceSchema)
	assertions.Contains(sentenceSchema.Properties, "evidence_ordinals")
}

// TestPersonBriefIsReachableOnlyThroughItsOwnRoutes pins the design's boundary:
// the brief is derived text about a third party and is exposed only where the
// owner asked for it. Nothing else in the HTTP contract may return it, which is
// what keeps it out of person search results and the CardDAV projection.
func TestPersonBriefIsReachableOnlyThroughItsOwnRoutes(t *testing.T) {
	t.Parallel()
	briefSchemas := []string{
		`"#/components/schemas/PersonBrief"`,
		`"#/components/schemas/PersonBriefVersionsResponse"`,
	}
	allowed := map[string]bool{
		"/api/v1/people/{id}/brief":          true,
		"/api/v1/people/{id}/brief/versions": true,
		"/api/v1/people/{id}/brief/reject":   true,
	}
	require := require.New(t)
	assert := assert.New(t)

	document := OpenAPIDocument()
	encoded, err := json.Marshal(document.Paths)
	require.NoError(err)
	var paths map[string]json.RawMessage
	require.NoError(json.Unmarshal(encoded, &paths))
	for path, definition := range paths {
		if allowed[path] {
			continue
		}
		for _, schema := range briefSchemas {
			assert.NotContains(string(definition), schema,
				path+" must not return a person brief")
		}
	}
	for path := range allowed {
		assert.Contains(paths, path)
	}
}
