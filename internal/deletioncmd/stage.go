package deletioncmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"

	"github.com/spf13/cobra"
	"go.kenn.io/msgvault/internal/daemonanalytics"
	"go.kenn.io/msgvault/internal/daemonclient"
	"go.kenn.io/msgvault/internal/search"
	apiclient "go.kenn.io/msgvault/pkg/client"
	"go.kenn.io/msgvault/pkg/client/generated"
)

const (
	analyticalCacheUnavailableCode = "analytical_cache_unavailable"
	analyticalCacheUnsupportedCode = "analytical_cache_unsupported"
)

func (r Runtime) Stage() *cobra.Command {
	var dryRun bool
	cmd := &cobra.Command{
		Use:   "stage-delete [query]",
		Short: "Stage messages matching a query or IDs for deletion",
		Long: `Stage the deletable messages matching a search query for deletion.

The search runs with the same semantics as msgvault search. Matches that no
source supports deleting, such as chats, meetings, and mail from IMAP or file imports, are
reported and skipped rather than rejecting the whole search. Use --dry-run to
see the same staged subset and counts without creating a batch.
Alternatively, pass a comma-separated --ids list to stage explicit internal
message IDs; this form bypasses search and analytical-cache readiness.
Review a created batch with show-deletion before running delete-staged.`,
		Args: cobra.ArbitraryArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			return r.runStageDelete(cmd, args, dryRun)
		},
	}
	cmd.Flags().BoolVar(&dryRun, "dry-run", false, "Show the staged subset and skipped counts without creating a deletion batch")
	cmd.Flags().Int64("source-id", 0, "Restrict staging to one exact source ID")
	cmd.Flags().String("ids", "", "Stage these comma-separated internal message IDs instead of a query")
	cmd.MarkFlagsMutuallyExclusive("ids", "source-id")
	return cmd
}

func (r Runtime) runStageDelete(cmd *cobra.Command, args []string, dryRun bool) error {
	queryText := strings.TrimSpace(strings.Join(args, " "))
	idsChanged := cmd.Flags().Changed("ids")
	if idsChanged && queryText != "" {
		return r.UsageError(cmd, errors.New("--ids cannot be combined with a search query"))
	}
	if idsChanged {
		return r.runStageDeleteFromIDs(cmd, dryRun)
	}
	return r.runStageDeleteFromQuery(cmd, queryText, dryRun)
}

func (r Runtime) runStageDeleteFromQuery(cmd *cobra.Command, queryText string, dryRun bool) error {
	parsed := search.ParseOR(queryText)
	if err := parsed.Err(); err != nil {
		return r.UsageError(cmd, err)
	}
	if parsed.IsEmpty() {
		return r.UsageError(cmd, errors.New("empty search query"))
	}
	sourceID, err := cmd.Flags().GetInt64("source-id")
	if err != nil {
		return r.UsageError(cmd, fmt.Errorf("invalid source ID: %w", err))
	}
	if cmd.Flags().Changed("source-id") && sourceID <= 0 {
		return r.UsageError(cmd, errors.New("source ID must be positive"))
	}

	// Default cache intent: a daemon this command has to spawn builds its
	// analytical cache before Explore runs, instead of answering 503.
	store, err := r.Open(cmd.Context(), daemonanalytics.IntentDefault)
	if err != nil {
		return fmt.Errorf("open store: %w", err)
	}
	defer func() { _ = store.Close() }()

	if parsed.HasAnyTextTerms() {
		if err := requireStageDeleteSearchIndex(cmd.Context(), store, queryText); err != nil {
			return err
		}
	}

	searchMode := generated.ExploreHTTPRequestSearchModeFullText
	limit := int64(1)
	filters := []generated.ExploreFilter{{
		Dimension: generated.ExploreFilterDimensionDeletion,
		Values:    []string{"active"},
	}}
	sourceIDChanged := cmd.Flags().Changed("source-id")
	if sourceIDChanged {
		filters = append(filters, generated.ExploreFilter{
			Dimension: generated.ExploreFilterDimensionSource,
			Values:    []string{strconv.FormatInt(sourceID, 10)},
		})
	}
	predicate := generated.ExploreHTTPRequest{
		Query:      &queryText,
		Filters:    filters,
		SearchMode: &searchMode,
	}
	exploreResp, err := daemonclient.APIResponse(store, func(client *apiclient.Client) (*generated.ExploreResp, error) {
		return client.ExploreWithResponse(cmd.Context(), &generated.ExploreRequestOptions{
			Body: &generated.ExploreBody{
				Filters:    predicate.Filters,
				Query:      predicate.Query,
				SearchMode: predicate.SearchMode,
				Limit:      &limit,
			},
		})
	})
	if err != nil {
		if shouldStageDeleteViaLiveSearch(cmd.Context(), store, err) {
			return r.runStageDeleteFromLiveSearch(cmd, store, queryText, sourceID, sourceIDChanged, dryRun)
		}
		return stageDeleteDaemonErr("explore search", err)
	}
	if exploreResp == nil || exploreResp.JSON200 == nil {
		return errors.New("explore search returned no response")
	}

	selection := generated.ExploreSelection{
		CacheRevision:       exploreResp.JSON200.CacheRevision,
		CandidateSnapshotID: exploreResp.JSON200.CandidateSnapshotID,
		Mode:                generated.ExploreSelectionModeAllMatching,
		Predicate:           predicate,
		SearchProvenance:    exploreResp.JSON200.SearchProvenance,
	}
	preflightResp, err := daemonclient.APIResponse(store, func(client *apiclient.Client) (*generated.PreflightExploreSelectionResp, error) {
		return client.PreflightExploreSelectionWithResponse(cmd.Context(), &generated.PreflightExploreSelectionRequestOptions{
			Body: &generated.PreflightExploreSelectionBody{Selection: selection},
		})
	})
	if err != nil {
		if shouldStageDeleteViaLiveSearch(cmd.Context(), store, err) {
			return r.runStageDeleteFromLiveSearch(cmd, store, queryText, sourceID, sourceIDChanged, dryRun)
		}
		return stageDeleteDaemonErr("preflight search selection", err)
	}
	if preflightResp == nil || preflightResp.JSON200 == nil {
		return errors.New("preflight search selection returned no response")
	}

	reviewed := preflightResp.JSON200
	if reviewed.DeletableCount < reviewed.Count {
		if _, err := fmt.Fprintf(cmd.OutOrStdout(),
			"Preflight: %d matching item(s); %d message(s) can be staged; %d item(s) will be skipped.\n",
			reviewed.Count, reviewed.DeletableCount, reviewed.Count-reviewed.DeletableCount); err != nil {
			return fmt.Errorf("write preflight summary: %w", err)
		}
	}

	description := "staged from CLI search"
	operationToken := preflightResp.JSON200.OperationToken
	stageResp, err := daemonclient.APIResponseWithStatuses(store, []int{200, 201}, func(client *apiclient.Client) (*generated.StageDeletionResp, error) {
		return client.StageDeletionWithResponse(cmd.Context(), &generated.StageDeletionRequestOptions{
			Body: &generated.StageDeletionBody{
				Description:    &description,
				DryRun:         &dryRun,
				OperationToken: &operationToken,
				Selection:      &selection,
			},
		})
	})
	if err != nil {
		return stageDeleteDaemonErr("stage deletion", err)
	}
	if stageResp == nil {
		return errors.New("stage deletion returned no response")
	}

	var result *generated.StageDeletionResponse
	switch {
	case stageResp.JSON200 != nil:
		result = stageResp.JSON200
	case stageResp.JSON201 != nil:
		result = stageResp.JSON201
	default:
		return errors.New("stage deletion returned no response body")
	}
	if result == nil {
		return errors.New("stage deletion returned no response body")
	}

	return writeStageDeleteOutcome(cmd.OutOrStdout(), result)
}

// shouldStageDeleteViaLiveSearch reports whether the daemon intentionally runs
// without an analytical cache (PostgreSQL or [analytics].engine = "sql"), as
// opposed to a SQLite archive whose cache is still building or needs rebuild.
func shouldStageDeleteViaLiveSearch(ctx context.Context, store *daemonclient.Client, err error) bool {
	var apiErr *daemonclient.APIError
	if !errors.As(err, &apiErr) {
		return false
	}
	switch apiErr.APIErrorCode() {
	case analyticalCacheUnsupportedCode:
		return true
	case analyticalCacheUnavailableCode:
		health, healthErr := store.GetHealth(ctx)
		if healthErr != nil || health == nil {
			return false
		}
		return health.AnalyticsEngine == "sql" || health.AnalyticsEngine == "postgres"
	default:
		return false
	}
}

func (r Runtime) runStageDeleteFromLiveSearch(
	cmd *cobra.Command,
	store *daemonclient.Client,
	queryText string,
	sourceID int64,
	sourceIDChanged bool,
	dryRun bool,
) error {
	searchMode := "deep"
	gmailParams := &generated.GetGmailIDsByFilterQuery{
		Q:          &queryText,
		SearchMode: &searchMode,
	}
	if sourceIDChanged {
		gmailParams.SourceID = &sourceID
	}
	gmailResp, err := daemonclient.APIResponse(store, func(client *apiclient.Client) (*generated.GetGmailIDsByFilterResp, error) {
		return client.GetGmailIDsByFilterWithResponse(cmd.Context(), &generated.GetGmailIDsByFilterRequestOptions{
			Query: gmailParams,
		})
	})
	if err != nil {
		return stageDeleteDaemonErr("search deletion targets", err)
	}
	if gmailResp == nil || gmailResp.JSON200 == nil {
		return errors.New("search deletion targets returned no response")
	}

	messageIDs := make([]int64, 0, len(gmailResp.JSON200.Targets))
	seen := make(map[int64]struct{}, len(gmailResp.JSON200.Targets))
	for _, target := range gmailResp.JSON200.Targets {
		if target.MessageID <= 0 || strings.TrimSpace(target.SourceMessageID) == "" {
			continue
		}
		if _, dup := seen[target.MessageID]; dup {
			continue
		}
		seen[target.MessageID] = struct{}{}
		messageIDs = append(messageIDs, target.MessageID)
	}

	hideDeleted := true
	limit := int64(1)
	deepParams := &generated.DeepSearchQuery{
		Q:           queryText,
		HideDeleted: &hideDeleted,
		Limit:       &limit,
	}
	if sourceIDChanged {
		deepParams.SourceID = &sourceID
	}
	deepResp, err := daemonclient.APIResponse(store, func(client *apiclient.Client) (*generated.DeepSearchResp, error) {
		return client.DeepSearchWithResponse(cmd.Context(), &generated.DeepSearchRequestOptions{
			Query: deepParams,
		})
	})
	if err != nil {
		return stageDeleteDaemonErr("search matching messages", err)
	}
	if deepResp == nil || deepResp.JSON200 == nil {
		return errors.New("search matching messages returned no response")
	}

	matchedCount := int64(len(messageIDs))
	if deepResp.JSON200.TotalCount >= 0 {
		matchedCount = max(deepResp.JSON200.TotalCount, matchedCount)
	} else {
		matchedCount = max(deepResp.JSON200.Count, matchedCount)
	}

	deletableCount := int64(len(messageIDs))
	if deletableCount < matchedCount {
		if _, err := fmt.Fprintf(cmd.OutOrStdout(),
			"Preflight: %d matching item(s); %d message(s) can be staged; %d item(s) will be skipped.\n",
			matchedCount, deletableCount, matchedCount-deletableCount); err != nil {
			return fmt.Errorf("write preflight summary: %w", err)
		}
	}

	if len(messageIDs) == 0 {
		if matchedCount == 0 {
			return errors.New("stage deletion: No messages matched the given criteria")
		}
		return stageDeleteDaemonErr("stage deletion", &daemonclient.APIError{
			Status:  http.StatusConflict,
			Code:    "selection_not_deletable",
			Message: "No item in the reviewed selection can be deleted from its source",
		})
	}

	description := "staged from CLI search"
	stageResp, err := daemonclient.APIResponseWithStatuses(store, []int{200, 201}, func(client *apiclient.Client) (*generated.StageDeletionResp, error) {
		return client.StageDeletionWithResponse(cmd.Context(), &generated.StageDeletionRequestOptions{
			Body: &generated.StageDeletionBody{
				Description: &description,
				DryRun:      &dryRun,
				MessageIds:  messageIDs,
			},
		})
	})
	if err != nil {
		return stageDeleteDaemonErr("stage deletion", err)
	}
	if stageResp == nil {
		return errors.New("stage deletion returned no response")
	}

	var result *generated.StageDeletionResponse
	switch {
	case stageResp.JSON200 != nil:
		result = stageResp.JSON200
	case stageResp.JSON201 != nil:
		result = stageResp.JSON201
	default:
		return errors.New("stage deletion returned no response body")
	}
	if result == nil {
		return errors.New("stage deletion returned no response body")
	}

	if matchedCount > result.MessageCount {
		skipped := matchedCount - result.MessageCount
		result.MatchedCount = &matchedCount
		result.SkippedCount = &skipped
	}

	return writeStageDeleteOutcome(cmd.OutOrStdout(), result)
}

func (r Runtime) runStageDeleteFromIDs(cmd *cobra.Command, dryRun bool) error {
	rawIDs, err := cmd.Flags().GetString("ids")
	if err != nil {
		return r.UsageError(cmd, fmt.Errorf("invalid --ids: %w", err))
	}
	messageIDs, err := ParseMessageIDs(rawIDs)
	if err != nil {
		return r.UsageError(cmd, err)
	}

	store, err := r.Open(cmd.Context(), daemonanalytics.IntentNone)
	if err != nil {
		return fmt.Errorf("open store: %w", err)
	}
	defer func() { _ = store.Close() }()

	description := "staged from CLI message IDs"
	stageResp, err := daemonclient.APIResponseWithStatuses(store, []int{200, 201}, func(client *apiclient.Client) (*generated.StageDeletionResp, error) {
		return client.StageDeletionWithResponse(cmd.Context(), &generated.StageDeletionRequestOptions{
			Body: &generated.StageDeletionBody{
				Description: &description,
				DryRun:      &dryRun,
				MessageIds:  messageIDs,
			},
		})
	})
	if err != nil {
		return stageDeleteMessageIDsDaemonErr(err)
	}
	if stageResp == nil {
		return errors.New("stage deletion returned no response")
	}

	var result *generated.StageDeletionResponse
	switch {
	case stageResp.JSON200 != nil:
		result = stageResp.JSON200
	case stageResp.JSON201 != nil:
		result = stageResp.JSON201
	default:
		return errors.New("stage deletion returned no response body")
	}
	if result == nil {
		return errors.New("stage deletion returned no response body")
	}

	return writeStageDeleteOutcome(cmd.OutOrStdout(), result)
}

// ParseMessageIDs validates the ordered ID list shared by stage, mark and purge.
func ParseMessageIDs(raw string) ([]int64, error) {
	parts := strings.Split(raw, ",")
	messageIDs := make([]int64, 0, len(parts))
	seen := make(map[int64]struct{}, len(parts))
	for _, part := range parts {
		value := strings.TrimSpace(part)
		if value == "" {
			return nil, errors.New("--ids must not contain empty message IDs")
		}
		messageID, err := strconv.ParseInt(value, 10, 64)
		if err != nil || messageID <= 0 {
			return nil, fmt.Errorf("message ID %q must be a positive integer", value)
		}
		if _, ok := seen[messageID]; ok {
			return nil, fmt.Errorf("duplicate message ID %d", messageID)
		}
		seen[messageID] = struct{}{}
		messageIDs = append(messageIDs, messageID)
	}
	return messageIDs, nil
}

func stageDeleteMessageIDsDaemonErr(err error) error {
	var apiErr *daemonclient.APIError
	if errors.As(err, &apiErr) && apiErr.APIErrorCode() == "multi_account_selection" {
		return fmt.Errorf("stage deletion: %s; stage IDs from one source per invocation", apiErr.Message)
	}
	return stageDeleteDaemonErr("stage deletion", err)
}

func writeStageDeleteOutcome(w io.Writer, result *generated.StageDeletionResponse) error {
	if result.DryRun {
		if _, err := fmt.Fprintf(w, "Dry run: %d message(s) would be staged; no deletion batch was created.\n", result.MessageCount); err != nil {
			return fmt.Errorf("write dry-run summary: %w", err)
		}
		if err := writeStageDeleteSkipped(w, result); err != nil {
			return err
		}
		return nil
	}
	if result.ID == nil || strings.TrimSpace(*result.ID) == "" {
		return errors.New("stage deletion response did not include a batch ID")
	}
	if _, err := fmt.Fprintf(w, "Staged %d message(s) for deletion in batch %s.\n", result.MessageCount, *result.ID); err != nil {
		return fmt.Errorf("write staging summary: %w", err)
	}
	if err := writeStageDeleteSkipped(w, result); err != nil {
		return err
	}
	if _, err := fmt.Fprintf(w, "Review with 'msgvault show-deletion %s', then execute with 'msgvault delete-staged %s'.\n", *result.ID, *result.ID); err != nil {
		return fmt.Errorf("write staging summary: %w", err)
	}
	return nil
}

// writeStageDeleteSkipped names the matches the daemon left out, so a
// narrower staged count than the search reported is never silent.
func writeStageDeleteSkipped(w io.Writer, result *generated.StageDeletionResponse) error {
	skipped := int64(0)
	if result.SkippedCount != nil {
		skipped = *result.SkippedCount
	}
	if skipped <= 0 {
		return nil
	}
	matched := skipped + result.MessageCount
	if result.MatchedCount != nil {
		matched = *result.MatchedCount
	}
	if _, err := fmt.Fprintf(w,
		"%d of %d item(s) were skipped: not found, already deleted, or not deletable from their source (such as chats, meetings, or mail from other sources).\n",
		skipped, matched); err != nil {
		return fmt.Errorf("write skipped summary: %w", err)
	}
	return nil
}

// requireStageDeleteSearchIndex blocks staging by text until the full-text index
// is a complete match set, instead of silently omitting messages. The probe also
// starts the daemon's background completeness check, so a retry succeeds once it
// finishes.
func requireStageDeleteSearchIndex(ctx context.Context, store *daemonclient.Client, queryText string) error {
	indexProbe, err := store.GetCLISearch(ctx, daemonclient.CLISearchRequest{Query: queryText, Limit: 1})
	if err != nil {
		return fmt.Errorf("check search index readiness: %w", err)
	}
	switch indexProbe.IndexState {
	case "":
		return nil
	case "building":
		return errors.New("the full-text search index is being rebuilt in the background, " +
			"so staging from search criteria could miss matching messages; " +
			"retry when the rebuild finishes")
	case "checking":
		return errors.New("full-text search index completeness is still being verified, " +
			"so staging from search criteria could miss matching messages; retry shortly")
	default:
		return errors.New("the full-text search index is incomplete or could not be verified, " +
			"so staging from search criteria could choose the wrong messages; " +
			"run msgvault rebuild-fts, then retry")
	}
}

// stageDeleteDaemonErr turns the daemon's structured rejections into
// actionable messages instead of bare API errors.
func stageDeleteDaemonErr(op string, err error) error {
	var apiErr *daemonclient.APIError
	if !errors.As(err, &apiErr) {
		return fmt.Errorf("%s: %w", op, err)
	}
	switch apiErr.APIErrorCode() {
	case analyticalCacheUnavailableCode:
		return fmt.Errorf("%s: %s; retry shortly if the analytical cache is still building, "+
			"or run 'msgvault build-cache' and rerun stage-delete", op, apiErr.Message)
	case "selection_not_deletable":
		return fmt.Errorf("%s: %s; nothing the search matched can be deleted from its "+
			"source. Deletion currently covers Gmail and Microsoft Graph mail only, so widen or retarget the "+
			"search, for example with --source-id <source-id>",
			op, apiErr.Message)
	case "multi_account_selection":
		return fmt.Errorf("%s: %s; rerun stage-delete once per source with --source-id",
			op, apiErr.Message)
	}
	return fmt.Errorf("%s: %w", op, err)
}
