package directory

import (
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/api/apiwire"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/store/enrichment/ledger"
	"go.kenn.io/msgvault/internal/store/personmerge"
)

func TestPersonMergeHTTPErrorMapping(t *testing.T) {
	t.Parallel()
	srv := Handler{Logger: slog.New(slog.DiscardHandler)}
	tests := []struct {
		name       string
		err        error
		wantStatus int
		wantCode   string
	}{
		{name: "invalid merge", err: personmerge.ErrInvalid,
			wantStatus: http.StatusBadRequest, wantCode: "person_merge_invalid"},
		{name: "missing merge", err: store.ErrPersonMergeNotFound,
			wantStatus: http.StatusNotFound, wantCode: "person_merge_not_found"},
		{name: "merge revision", err: store.ErrPersonRevisionConflict,
			wantStatus: http.StatusConflict, wantCode: "person_merge_revision_conflict"},
		{name: "split revision", err: store.ErrPersonSplitRevision,
			wantStatus: http.StatusConflict, wantCode: "person_merge_revision_conflict"},
		{name: "merge retry", err: store.ErrPersonMergeIdempotency,
			wantStatus: http.StatusConflict, wantCode: "person_merge_idempotency_conflict"},
		{name: "split retry", err: store.ErrPersonSplitIdempotency,
			wantStatus: http.StatusConflict, wantCode: "person_split_idempotency_conflict"},
		{name: "split reviewed", err: store.ErrPersonSplitReviewed,
			wantStatus: http.StatusConflict, wantCode: "person_split_reviewed_candidates"},
		{name: "split participants", err: personmerge.ErrSplitParticipants,
			wantStatus: http.StatusBadRequest, wantCode: "person_split_invalid_participants"},
		{name: "candidate state", err: store.ErrPersonMergeCandidateState,
			wantStatus: http.StatusConflict, wantCode: "person_merge_candidate_state_changed"},
		{name: "candidate current changed", err: store.ErrPersonMergeCandidateCurrentChanged,
			wantStatus: http.StatusConflict, wantCode: "person_merge_candidate_state_changed"},
		{name: "missing candidate", err: store.ErrPersonMergeCandidateNotFound,
			wantStatus: http.StatusNotFound, wantCode: "person_merge_candidate_not_found"},
		{name: "snapshot", err: personmerge.ErrSnapshotCorrupt,
			wantStatus: http.StatusInternalServerError, wantCode: "person_merge_snapshot_corrupt"},
		{name: "internal", err: errors.New("private driver detail"),
			wantStatus: http.StatusInternalServerError, wantCode: "person_merge_failed"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			require := require.New(t)
			assert := assert.New(t)
			response := httptest.NewRecorder()
			srv.writePersonMergeError(response, test.err)
			assert.Equal(test.wantStatus, response.Code)
			var apiErr apiwire.ErrorResponse
			require.NoError(json.Unmarshal(response.Body.Bytes(), &apiErr))
			assert.Equal(test.wantCode, apiErr.Error)
			assert.NotContains(response.Body.String(), "private driver detail")
			if errors.Is(test.err, store.ErrPersonMergeCandidateCurrentChanged) {
				assert.NotContains(apiErr.Message, "reload and retry")
				assert.Contains(apiErr.Message, "reject this candidate")
			}
		})
	}
}

func TestPersonProfileHTTPDeleteReportsConflicts(t *testing.T) {
	t.Parallel()
	srv := Handler{Logger: slog.New(slog.DiscardHandler)}
	for _, test := range []struct {
		name       string
		err        error
		code       string
		wantSubstr string
	}{
		{name: "CardDAV publication", err: store.ErrPersonCardDAVPublished, code: "person_carddav_published"},
		{name: "enrichment dispatch", err: ledger.ErrDispatchInProgress, code: "person_enrichment_dispatch_in_progress"},
		{
			name: "referenced with details",
			err: &store.PersonReferencedError{
				PersonID: 9, Total: 1,
				References: []store.PersonReference{{Kind: "person", OwnerID: 4, OwnerName: "Bob", FieldSlug: "mentor"}},
			},
			code:       "person_referenced",
			wantSubstr: `person 4 (\"Bob\") field \"mentor\"`,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			response := httptest.NewRecorder()
			srv.writePersonError(response, test.err)
			assert.Equal(t, http.StatusConflict, response.Code)
			assert.Contains(t, response.Body.String(), `"`+test.code+`"`)
			if test.wantSubstr != "" {
				assert.Contains(t, response.Body.String(), test.wantSubstr)
			}
		})
	}
}
