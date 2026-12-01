package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestPersonObservationsHTTPRoundTrip(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	srv, _, personID, _ := newPersonFactAPIFixtureWithoutClaims(t)
	base := fmt.Sprintf("/api/v1/people/%d/observations", personID)
	added := doRequest(t, srv.Router(), http.MethodPost, base, []byte(`{"content":"[person] swims","kind":"state"}`), nil)
	require.Equal(http.StatusCreated, added.Code, added.Body.String())
	var row struct {
		ID         int64  `json:"id"`
		UpdatedAt  string `json:"updated_at"`
		ContentKey string `json:"content_key"`
	}
	require.NoError(json.Unmarshal(added.Body.Bytes(), &row))
	require.Positive(row.ID)
	require.NotEmpty(row.UpdatedAt)
	list := doRequest(t, srv.Router(), http.MethodGet, base, nil, nil)
	require.Equal(http.StatusOK, list.Code, list.Body.String())
	assert.Equal("no-store", list.Header().Get("Cache-Control"))
	var page struct {
		Observations []map[string]any `json:"observations"`
		Total        int              `json:"total"`
	}
	require.NoError(json.Unmarshal(list.Body.Bytes(), &page))
	assert.Equal(1, page.Total)
	require.Len(page.Observations, 1)
	assert.Equal("[PERSON] swims", page.Observations[0]["content"])
	detailPath := fmt.Sprintf("/api/v1/observations/%d", row.ID)
	detail := doRequest(t, srv.Router(), http.MethodGet, detailPath, nil, nil)
	require.Equal(http.StatusOK, detail.Code, detail.Body.String())
	assert.Contains(detail.Body.String(), `"events"`)
	body := []byte(fmt.Sprintf(`{"action":"reject","expected_updated_at":%q}`, row.UpdatedAt))
	decision := doRequest(t, srv.Router(), http.MethodPost, detailPath+"/decisions", body, nil)
	require.Equal(http.StatusOK, decision.Code, decision.Body.String())
	stale := doRequest(t, srv.Router(), http.MethodPost, detailPath+"/decisions", body, nil)
	assert.Equal(http.StatusConflict, stale.Code, stale.Body.String())
	suppressionPath := fmt.Sprintf("/api/v1/people/%d/observation-suppressions", personID)
	suppressed := doRequest(t, srv.Router(), http.MethodGet, suppressionPath, nil, nil)
	require.Equal(http.StatusOK, suppressed.Code, suppressed.Body.String())
	assert.Contains(suppressed.Body.String(), row.ContentKey)
	cleared := doRequest(t, srv.Router(), http.MethodDelete, suppressionPath+"/"+row.ContentKey, nil, nil)
	assert.Equal(http.StatusNoContent, cleared.Code, cleared.Body.String())
}
func TestPersonObservationsHTTPSensitivityAndValidation(t *testing.T) {
	check := assert.New(t)
	require := require.New(t)
	srv, _, personID, _ := newPersonFactAPIFixtureWithoutClaims(t)
	base := fmt.Sprintf("/api/v1/people/%d/observations", personID)
	added := doRequest(t, srv.Router(), http.MethodPost, base, []byte(`{"content":"[PERSON] has a mortgage"}`), nil)
	require.Equal(http.StatusCreated, added.Code, added.Body.String())
	var row struct {
		ID int64 `json:"id"`
	}
	require.NoError(json.Unmarshal(added.Body.Bytes(), &row))
	list := doRequest(t, srv.Router(), http.MethodGet, base, nil, nil)
	require.Equal(http.StatusOK, list.Code)
	check.JSONEq(`{"observations":[],"total":0}`, list.Body.String())
	list = doRequest(t, srv.Router(), http.MethodGet, base+"?include_sensitive=true", nil, nil)
	require.Equal(http.StatusOK, list.Code)
	check.Contains(list.Body.String(), "mortgage")
	detail := fmt.Sprintf("/api/v1/observations/%d", row.ID)
	check.Equal(http.StatusNotFound, doRequest(t, srv.Router(), http.MethodGet, detail, nil, nil).Code)
	check.Equal(http.StatusOK, doRequest(t, srv.Router(), http.MethodGet, detail+"?include_sensitive=true", nil, nil).Code)
	for _, query := range []string{"?limit=-1", "?offset=-1", "?include_sensitive=perhaps", "?level=unknown", "?status=unknown", "?kind=unknown", "?as_of=yesterday"} {
		t.Run(query, func(t *testing.T) {
			assert := assert.New(t)
			response := doRequest(t, srv.Router(), http.MethodGet, base+query, nil, nil)
			assert.Equal(http.StatusBadRequest, response.Code, response.Body.String())
		})
	}
	for _, body := range []string{`{"content":"no token"}`, `{"content":"[PERSON] runs","unknown":true}`, `{"content":"[PERSON] runs","categories":["unknown"]}`} {
		response := doRequest(t, srv.Router(), http.MethodPost, base, []byte(body), nil)
		check.Equal(http.StatusBadRequest, response.Code, response.Body.String())
	}
}

func TestPersonObservationDecisionResponseOmitsSensitiveContent(t *testing.T) {
	srv, _, personID, _ := newPersonFactAPIFixtureWithoutClaims(t)
	base := fmt.Sprintf("/api/v1/people/%d/observations", personID)
	added := doRequest(t, srv.Router(), http.MethodPost, base, []byte(`{"content":"[PERSON] has a mortgage","categories":["finances"]}`), nil)
	require.Equal(t, http.StatusCreated, added.Code, added.Body.String())
	var row struct {
		ID        int64  `json:"id"`
		UpdatedAt string `json:"updated_at"`
	}
	require.NoError(t, json.Unmarshal(added.Body.Bytes(), &row))
	path := fmt.Sprintf("/api/v1/observations/%d", row.ID)
	require.Equal(t, http.StatusNotFound, doRequest(t, srv.Router(), http.MethodGet, path, nil, nil).Code)
	body := []byte(fmt.Sprintf(`{"action":"pin","expected_updated_at":%q}`, row.UpdatedAt))
	response := doRequest(t, srv.Router(), http.MethodPost, path+"/decisions", body, nil)
	require.Equal(t, http.StatusOK, response.Code, response.Body.String())
	var result map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(response.Body.Bytes(), &result))
	assert.Equal(t, json.RawMessage(fmt.Sprint(row.ID)), result["id"])
	assert.NotEmpty(t, result["updated_at"])
	assert.Equal(t, json.RawMessage(`"pin"`), result["action"])
	assert.Len(t, result, 3)
	for _, field := range []string{"content", "content_key", "subject_ref", "categories", "confidence_bp", "valid_from", "valid_until", "occurs_on", "mention_count", "supported_count", "first_seen_at", "last_seen_at"} {
		assert.NotContains(t, result, field)
	}
	detail := doRequest(t, srv.Router(), http.MethodGet, path+"?include_sensitive=true", nil, nil)
	require.Equal(t, http.StatusOK, detail.Code)
	assert.Contains(t, detail.Body.String(), `"pinned":true`)
	assert.Contains(t, detail.Body.String(), "mortgage")
}
