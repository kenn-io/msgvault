package api

import (
	"context"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/danielgtaylor/huma/v2"
	"go.kenn.io/msgvault/internal/accountops"
	"go.kenn.io/msgvault/internal/agentgrant"
	"go.kenn.io/msgvault/internal/api/apiwire"
	"go.kenn.io/msgvault/internal/store"
)

type cliAccountUpdateInput struct {
	Body accountops.UpdateRequest
}

type cliAccountUpdateOutput struct {
	Body accountops.UpdateResult
}

type cliAccountMergeInput struct{ Body accountops.MergeRequest }
type cliAccountMergeOutput struct{ Body accountops.AccountMergeResult }

// agentRequestWait is how long a merge waits for running agent requests.
const agentRequestWait = 15 * time.Second

// endWidenedGrants stops the agent tokens that a merge would widen, before the
// merge starts, so that no request reads the moved messages with them. finish
// ends them for good if the merge happened, and returns their labels. A dry run
// only names them.
func (s *Server) endWidenedGrants(ctx context.Context, from, into *store.Source, dryRun bool) (finish func(merged bool) []string, err error) {
	if s.agentGrants == nil { // agent access is turned off
		return func(bool) []string { return nil }, nil
	}
	widened := func(grant agentgrant.Grant) bool {
		return grant.WidenedByMerge(
			agentgrant.SourceRef{Type: from.SourceType, Identifier: from.Identifier},
			agentgrant.SourceRef{Type: into.SourceType, Identifier: into.Identifier},
		)
	}
	if !dryRun {
		ctx, cancel := context.WithTimeout(ctx, agentRequestWait)
		defer cancel()
		finish, err := s.agentGrants.Suspend(ctx, widened)
		if err != nil {
			return nil, fmt.Errorf("%w. Try again, or revoke these tokens and restart the daemon", err)
		}
		return finish, nil
	}
	return func(bool) []string {
		var labels []string
		for _, grant := range s.agentGrants.List() {
			if widened(grant) {
				labels = append(labels, grant.Label)
			}
		}
		slices.Sort(labels)
		return labels
	}, nil
}

func registerCLIAccountHumaRoutes(api huma.API) {
	huma.Register(api, apiwire.WithAPIKeySecurity(huma.Operation{
		OperationID: "mergeCLIAccounts", Method: http.MethodPost, Path: "/cli/account/merge",
		Tags: []string{cliRouteTag}, Summary: "Merge one archive source into another", SkipValidateBody: true,
		Errors: []int{http.StatusBadRequest, http.StatusNotFound, http.StatusInternalServerError, http.StatusServiceUnavailable},
	}), func(ctx context.Context, input *cliAccountMergeInput) (*cliAccountMergeOutput, error) {
		s := servingServer(ctx)
		st, ok := s.store.(accountops.MergeStore)
		if !ok {
			return nil, huma.Error503ServiceUnavailable("Source maintenance is unavailable")
		}
		result, err := accountops.MergeAccounts(ctx, st, input.Body, s.endWidenedGrants)
		if err != nil && len(result.AgentTokensEnded) > 0 {
			s.logger.Error("account merge ended with an uncertain outcome", "error", err)
			return nil, huma.Error500InternalServerError("The merge failed, but it may be in the archive. " +
				"Check the accounts before you try again. These agent tokens ended; issue new ones if you still need them: " +
				strings.Join(result.AgentTokensEnded, ", "))
		}
		if err != nil {
			return nil, s.operationError(err, accountOperationErrorPolicy, "Failed to merge accounts")
		}
		// A committed merge moves data read by the analytics cache and bumps
		// account-identity revision. Dry runs and journaled retries do neither.
		if !result.DryRun && !result.AlreadyMerged {
			s.scheduleAccountIdentityCacheRebuild(ctx)
			s.pokeSyncAlerts()
		}
		return &cliAccountMergeOutput{Body: result}, nil
	})
	huma.Register(api, apiwire.WithAPIKeySecurity(huma.Operation{
		OperationID:      "updateCLIAccount",
		Method:           http.MethodPost,
		Path:             "/cli/account",
		Tags:             []string{cliRouteTag},
		Summary:          "Update an account for CLI use",
		SkipValidateBody: true,
		Errors:           []int{http.StatusBadRequest, http.StatusNotFound, http.StatusInternalServerError, http.StatusServiceUnavailable},
	}), func(ctx context.Context, input *cliAccountUpdateInput) (*cliAccountUpdateOutput, error) {
		s := servingServer(ctx)
		result, err := s.updateCLIAccount(ctx, input.Body)
		if err != nil {
			return nil, err
		}
		return &cliAccountUpdateOutput{Body: result}, nil
	})
}
