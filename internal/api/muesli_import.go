package api

import (
	"context"
	"net/http"

	"github.com/danielgtaylor/huma/v2"
	"go.kenn.io/msgvault/internal/api/apiwire"
	"go.kenn.io/msgvault/internal/muesli"
)

const muesliImportEndpointPath = "/api/v1/import/muesli"

type MuesliImporter interface {
	ImportMuesli(ctx context.Context, req muesli.RemoteRequest) (muesli.RemoteResult, error)
}

func registerMuesliImportRoute(api huma.API) {
	registerMuesliRecordingRoute(api)
	op := rawAPIV1Operation("importMuesli", http.MethodPost, "/import/muesli", "Import one recorder-local Muesli meeting")
	op.RequestBody = apiwire.JSONRequestBodyFor[muesli.RemoteRequest](api)
	op.Responses = apiwire.JSONResponsesFor[muesli.RemoteResult](api, http.StatusOK, http.StatusCreated)
	op.Errors = []int{400, 401, 404, 413, 415, 422, 500, 503}
	apiwire.RegisterRawRoute(api, op, withServer((*Server).handleMuesliImport))
}

var muesliImportErrors = recorderImportErrors{"Muesli", muesli.ErrRemoteMalformed, muesli.ErrRemoteTooLarge, muesli.ErrRemoteValidation, muesli.ErrRemoteRecordValidation}

func (s *Server) handleMuesliImport(w http.ResponseWriter, r *http.Request) {
	var run func(context.Context, muesli.RemoteRequest) (muesli.RemoteResult, error)
	if importer, ok := s.store.(MuesliImporter); ok && importer != nil {
		run = importer.ImportMuesli
	}
	serveRecorderImport(s, w, r, muesliImportEndpointPath, muesliImportErrors, muesli.DecodeRemoteRequest, run, func(result muesli.RemoteResult) bool { return result.Status == "created" })
}
