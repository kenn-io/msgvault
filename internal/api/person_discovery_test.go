package api

import (
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestPersonDiscoveryHTTPRejectsNegativeScopeBeforeSearch(t *testing.T) {
	assert := assert.New(t)
	engine := &fakePersonSearchEngine{}
	srv := newSemanticPersonSearchServer(t, engine, VectorStatusReady, "")
	response := semanticPersonSearchRequest(t, srv, []byte(`{"query":"equipment","organization_id":-1}`), "")
	assert.Equal(http.StatusBadRequest, response.Code)
	assert.Empty(engine.queries)
}
