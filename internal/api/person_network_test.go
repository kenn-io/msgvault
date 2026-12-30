package api

import (
	"testing"

	"github.com/danielgtaylor/huma/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestPersonNetworkOpenAPIDocumentsDepthBounds(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	for _, document := range []*huma.OpenAPI{OpenAPIDocument(), OpenAPIClientDocument()} {
		operation := document.Paths["/api/v1/people/{id}/network"].Get
		require.NotNil(operation)
		depth := personNetworkDepthParameter(t, operation.Parameters)
		require.NotNil(depth.Schema)
		require.NotNil(depth.Schema.Minimum)
		require.NotNil(depth.Schema.Maximum)
		assert.Equal(1, depth.Schema.Default)
		assert.InDelta(1.0, *depth.Schema.Minimum, 0)
		assert.InDelta(3.0, *depth.Schema.Maximum, 0)
	}
}

func personNetworkDepthParameter(t *testing.T, parameters []*huma.Param) *huma.Param {
	t.Helper()
	for _, parameter := range parameters {
		if parameter.Name == "depth" {
			return parameter
		}
	}
	require.Fail(t, "depth parameter is not documented")
	return nil
}
