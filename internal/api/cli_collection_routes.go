package api

import (
	"context"
	"net/http"

	"github.com/danielgtaylor/huma/v2"
	"go.kenn.io/msgvault/internal/api/apiwire"
	"go.kenn.io/msgvault/internal/collectionops"
)

type cliCollectionCreateInput struct {
	Body collectionops.CreateRequest
}

type cliCollectionRenameInput struct {
	Body collectionops.RenameRequest
}

type cliCollectionSourcesInput struct {
	Name string `path:"name" doc:"Collection name"`
	Body collectionops.SourcesRequest
}

type cliCollectionDeleteInput struct {
	Name string `path:"name" doc:"Collection name"`
}

type cliCollectionMutationOutput struct {
	Body collectionops.MutationResult
}

func registerCLICollectionHumaRoutes(api huma.API) {
	huma.Register(api, apiwire.WithAPIKeySecurity(huma.Operation{
		OperationID:      "createCLICollection",
		Method:           http.MethodPost,
		Path:             "/cli/collections",
		Tags:             []string{cliRouteTag},
		Summary:          "Create a collection for CLI use",
		SkipValidateBody: true,
		Errors:           []int{http.StatusBadRequest, http.StatusNotFound, http.StatusInternalServerError, http.StatusServiceUnavailable},
	}), func(ctx context.Context, input *cliCollectionCreateInput) (*cliCollectionMutationOutput, error) {
		s := servingServer(ctx)
		result, err := s.createCLICollection(ctx, input.Body)
		if err != nil {
			return nil, err
		}
		return &cliCollectionMutationOutput{Body: result}, nil
	})

	huma.Register(api, apiwire.WithAPIKeySecurity(huma.Operation{
		OperationID: "renameCLICollection",
		Method:      http.MethodPatch,
		Path:        "/cli/collections",
		Tags:        []string{cliRouteTag},
		Summary:     "Rename a collection for CLI use",
		Errors:      []int{http.StatusBadRequest, http.StatusNotFound, http.StatusInternalServerError, http.StatusServiceUnavailable},
	}), func(ctx context.Context, input *cliCollectionRenameInput) (*cliCollectionMutationOutput, error) {
		result, err := servingServer(ctx).renameCLICollection(ctx, input.Body)
		if err != nil {
			return nil, err
		}
		return &cliCollectionMutationOutput{Body: result}, nil
	})

	huma.Register(api, apiwire.WithAPIKeySecurity(huma.Operation{
		OperationID:      "addCLICollectionSources",
		Method:           http.MethodPatch,
		Path:             "/cli/collections/{name}/sources",
		Tags:             []string{cliRouteTag},
		Summary:          "Add accounts to a CLI collection",
		SkipValidateBody: true,
		Errors:           []int{http.StatusBadRequest, http.StatusNotFound, http.StatusInternalServerError, http.StatusServiceUnavailable},
	}), func(ctx context.Context, input *cliCollectionSourcesInput) (*cliCollectionMutationOutput, error) {
		s := servingServer(ctx)
		result, err := s.addCLICollectionSources(ctx, input.Name, input.Body)
		if err != nil {
			return nil, err
		}
		return &cliCollectionMutationOutput{Body: result}, nil
	})

	huma.Register(api, apiwire.WithAPIKeySecurity(huma.Operation{
		OperationID:      "removeCLICollectionSources",
		Method:           http.MethodDelete,
		Path:             "/cli/collections/{name}/sources",
		Tags:             []string{cliRouteTag},
		Summary:          "Remove accounts from a CLI collection",
		SkipValidateBody: true,
		Errors:           []int{http.StatusBadRequest, http.StatusNotFound, http.StatusInternalServerError, http.StatusServiceUnavailable},
	}), func(ctx context.Context, input *cliCollectionSourcesInput) (*cliCollectionMutationOutput, error) {
		s := servingServer(ctx)
		result, err := s.removeCLICollectionSources(ctx, input.Name, input.Body)
		if err != nil {
			return nil, err
		}
		return &cliCollectionMutationOutput{Body: result}, nil
	})

	huma.Register(api, apiwire.WithAPIKeySecurity(huma.Operation{
		OperationID: "deleteCLICollection",
		Method:      http.MethodDelete,
		Path:        "/cli/collections/{name}",
		Tags:        []string{cliRouteTag},
		Summary:     "Delete a CLI collection",
		Errors:      []int{http.StatusBadRequest, http.StatusNotFound, http.StatusInternalServerError, http.StatusServiceUnavailable},
	}), func(ctx context.Context, input *cliCollectionDeleteInput) (*cliCollectionMutationOutput, error) {
		s := servingServer(ctx)
		result, err := s.deleteCLICollection(ctx, input.Name)
		if err != nil {
			return nil, err
		}
		return &cliCollectionMutationOutput{Body: result}, nil
	})
}
