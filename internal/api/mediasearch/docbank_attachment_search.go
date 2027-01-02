package mediasearch

import (
	"cmp"
	"context"
	"errors"
	"log/slog"
	"slices"
	"time"

	"go.kenn.io/msgvault/internal/api/apiwire"
	"go.kenn.io/msgvault/internal/docbankmedia"
	"go.kenn.io/msgvault/internal/personscope"
	"go.kenn.io/msgvault/internal/store/docbank"
)

type DocbankAttachmentReader struct {
	Client            *docbankmedia.Client
	Store             *docbank.Store
	Destination       string
	Folder            string
	SearchProfile     string
	MaxSearchVersions int
}

// MediaAttachmentResult links extracted text to a visible message attachment.
type MediaAttachmentResult struct {
	MessageID       int64      `json:"message_id"`
	ConversationID  int64      `json:"conversation_id"`
	AttachmentID    int64      `json:"attachment_id"`
	Filename        string     `json:"filename"`
	ContainingTitle string     `json:"containing_title"`
	OccurredAt      *time.Time `json:"occurred_at,omitempty"`
	Excerpt         string     `json:"excerpt"`
}

type MediaAttachmentSearch struct {
	RequestedMode string                      `json:"requested_mode"`
	ActualMode    string                      `json:"actual_mode"`
	Coverage      docbankmedia.SearchCoverage `json:"coverage" doc:"Coverage of delivered mirrored versions, excluding files awaiting upload"`
	Partial       bool                        `json:"partial"`
	Degradations  []string                    `json:"degradations"`
	Results       []MediaAttachmentResult     `json:"results"`
	Truncated     bool                        `json:"truncated"`
	Error         *apiwire.ErrorResponse      `json:"error,omitempty"`
}

// docbankCallContext uses remoteCtx when the caller already bounded Docbank
// I/O, or starts a fresh Docbank budget from ctx right before remote calls so
// local SQLite work does not consume Docbank's timeout.
func docbankCallContext(ctx, remoteCtx context.Context) (context.Context, context.CancelFunc) {
	if remoteCtx != nil {
		return remoteCtx, func() {}
	}
	return context.WithTimeout(ctx, docbankBudget(ctx, 0))
}

// SearchAttachments searches delivered mirrored attachments. Unscoped archive
// searches with a configured mirror folder query Docbank once under that folder
// and map hits to currently visible messages, falling back to an eligible
// version fence if excluded files crowd out visible results. Person-scoped or
// folderless searches fence exact delivered versions in bounded batches.
func (reader *DocbankAttachmentReader) SearchAttachments(ctx, remoteCtx context.Context, query, mode string, limit int, scope *personscope.Scope, resolve func() (*personscope.Scope, error)) (MediaAttachmentSearch, error) {
	if scope == nil && reader.Folder != "" {
		return reader.searchFolderAttachments(ctx, remoteCtx, query, mode, limit, resolve)
	}
	return reader.searchFencedAttachments(ctx, remoteCtx, query, mode, limit, scope, resolve, nil)
}

func (reader *DocbankAttachmentReader) searchFencedAttachments(ctx, remoteCtx context.Context, query, mode string, limit int, scope *personscope.Scope, resolve func() (*personscope.Scope, error), fallbackHits []docbankmedia.SearchHit) (MediaAttachmentSearch, error) {
	response := MediaAttachmentSearch{Results: []MediaAttachmentResult{}, RequestedMode: mode, ActualMode: "unavailable", Coverage: docbankmedia.SearchCoverage{State: "unknown"}, Degradations: []string{}}
	fail := func(err error) (MediaAttachmentSearch, error) {
		response.Error = attachmentSearchError(err)
		return response, err
	}
	versions, err := reader.Store.DocumentSearchVersions(ctx, reader.Destination, scope)
	if err != nil {
		response.Error = &apiwire.ErrorResponse{Error: "server_error", Message: "Attachment search is unavailable."}
		return response, err
	}
	profile, actual, err := searchProfile(mode, reader.SearchProfile)
	if err != nil {
		return fail(err)
	}
	if actual != mode {
		response.Partial = true
		response.Degradations = append(response.Degradations, "semantic_unconfigured")
	}
	request := docbankmedia.SearchRequest{Query: query, Mode: actual, ContentFirst: true, Profile: profile, Limit: limit}
	if len(versions) == 0 {
		response.Partial = response.Partial || mode != mediaSearchModeLexical
		return response, nil
	}
	callCtx, cancel := docbankCallContext(ctx, remoteCtx)
	defer cancel()
	fence, err := reader.Client.VaultFence(callCtx, versions)
	if err != nil {
		response.Error = attachmentSearchError(err)
		return response, err
	}
	request.Fence = &fence
	maxVersions := docbankmedia.MaxSearchVersions
	if reader.MaxSearchVersions > 0 {
		maxVersions = reader.MaxSearchVersions
	}
	var hits []docbankmedia.SearchHit
	batchSucceeded := false
	batchFailed := false
	for chunk := range slices.Chunk(versions, maxVersions) {
		fence.ContentVersionIDs = chunk
		report, err := reader.Client.SearchDocuments(callCtx, request)
		if err != nil {
			if !batchSucceeded {
				response.Error = attachmentSearchError(err)
				return response, err
			}
			slog.WarnContext(ctx, "search mirrored attachments", "code", attachmentSearchError(err).Error)
			batchFailed = true
			response.Truncated = true
			response.Partial = true
			response.Coverage.State = "incomplete"
			break
		}
		applyAttachmentSearchReport(&response, mode, report, !batchSucceeded)
		batchSucceeded = true
		hits = append(hits, report.Results...)
		response.Truncated = response.Truncated || report.Truncated
	}
	if batchFailed && len(fallbackHits) > 0 {
		seen := make(map[string]bool, len(hits))
		for _, hit := range hits {
			seen[hit.ContentVersionID] = true
		}
		for _, hit := range fallbackHits {
			if !seen[hit.ContentVersionID] {
				seen[hit.ContentVersionID] = true
				hits = append(hits, hit)
			}
		}
	}
	if len(versions) > maxVersions {
		slices.SortStableFunc(hits, func(a, b docbankmedia.SearchHit) int { return cmp.Compare(a.Rank, b.Rank) })
	}
	if err := reader.visible(ctx, &response, hits, limit, resolve); err != nil {
		response.Error = &apiwire.ErrorResponse{Error: "server_error", Message: "Attachment search is unavailable."}
		return response, err
	}
	return response, nil
}

func applyAttachmentSearchReport(response *MediaAttachmentSearch, requestedMode string, report docbankmedia.SearchReport, first bool) {
	if first {
		response.ActualMode = report.ActualMode
		response.Coverage.State = report.Coverage.State
	} else {
		if response.ActualMode != report.ActualMode {
			response.ActualMode = mediaSearchModeLexical
		}
		if response.Coverage.State != report.Coverage.State {
			response.Coverage.State = "incomplete"
		}
	}
	response.Coverage.BindingRequired = response.Coverage.BindingRequired || report.Coverage.BindingRequired
	response.Coverage.ScopedDocuments += report.Coverage.ScopedDocuments
	response.Coverage.CompleteDocuments += report.Coverage.CompleteDocuments
	response.Degradations = append(response.Degradations, report.Degradations...)
	response.Partial = response.Partial || requestedMode != report.ActualMode || len(response.Degradations) > 0 ||
		(report.ActualMode != mediaSearchModeLexical && report.Coverage.State != "complete")
}

func (reader *DocbankAttachmentReader) searchFolderAttachments(ctx, remoteCtx context.Context, query, mode string, limit int, resolve func() (*personscope.Scope, error)) (MediaAttachmentSearch, error) {
	response := MediaAttachmentSearch{Results: []MediaAttachmentResult{}, RequestedMode: mode, ActualMode: "unavailable", Coverage: docbankmedia.SearchCoverage{State: "unknown"}, Degradations: []string{}}
	hasVisible, err := reader.Store.HasVisibleDocumentSearchVersion(ctx, reader.Destination)
	if err != nil {
		response.Error = &apiwire.ErrorResponse{Error: "server_error", Message: "Attachment search is unavailable."}
		return response, err
	}
	profile, actual, err := searchProfile(mode, reader.SearchProfile)
	if err != nil {
		response.Error = attachmentSearchError(err)
		return response, err
	}
	if actual != mode {
		response.Partial = true
		response.Degradations = append(response.Degradations, "semantic_unconfigured")
	}
	if !hasVisible {
		response.Partial = response.Partial || mode != mediaSearchModeLexical
		return response, nil
	}
	callCtx, cancel := docbankCallContext(ctx, remoteCtx)
	defer cancel()
	request := docbankmedia.SearchRequest{
		Query:        query,
		Mode:         actual,
		ContentFirst: true,
		Profile:      profile,
		Limit:        docbankmedia.MaxSearchResults,
		Scope: &docbankmedia.SearchScope{
			Kind:    "all_live",
			Filters: &docbankmedia.SearchScopeFilters{UnderPath: reader.Folder},
		},
	}
	report, err := reader.Client.SearchDocuments(callCtx, request)
	if err != nil {
		response.Error = attachmentSearchError(err)
		return response, err
	}
	applyAttachmentSearchReport(&response, mode, report, true)
	response.Truncated = report.Truncated
	if err := reader.visible(ctx, &response, report.Results, limit, resolve); err != nil {
		response.Error = &apiwire.ErrorResponse{Error: "server_error", Message: "Attachment search is unavailable."}
		return response, err
	}
	if report.Truncated && len(response.Results) < limit {
		// Excluded or deleted files in the mirror folder may have crowded out
		// visible matches above Docbank's candidate cap. Fall back to an
		// eligible-version fence under the remaining remote budget, preserving
		// known folder hits if the fallback stops early or cannot finish.
		fenced, fallbackErr := reader.searchFencedAttachments(ctx, callCtx, query, mode, limit, nil, resolve, report.Results)
		if fallbackErr == nil {
			return fenced, nil
		}
		if _, scopeErr := errors.AsType[*mediaSearchScopeError](fallbackErr); scopeErr || ctx.Err() != nil {
			return fenced, fallbackErr
		}
		slog.WarnContext(ctx, "search mirrored attachments fallback", "code", attachmentSearchError(fallbackErr).Error)
		response.Truncated = true
		response.Partial = true
		response.Coverage.State = "incomplete"
	}
	return response, nil
}

// visible replaces response.Results with the hits' attachments in the current
// scope, in the supplied hit order.
func (reader *DocbankAttachmentReader) visible(ctx context.Context, response *MediaAttachmentSearch, hits []docbankmedia.SearchHit, limit int, resolve func() (*personscope.Scope, error)) error {
	response.Results = []MediaAttachmentResult{}
	scope, err := resolve()
	if err != nil {
		return &mediaSearchScopeError{err}
	}
	ids := make([]string, 0, len(hits))
	for _, hit := range hits {
		ids = append(ids, hit.ContentVersionID)
	}
	occurrences, err := reader.Store.DocumentSearchOccurrences(ctx, reader.Destination, scope, ids, limit)
	if err != nil {
		return err
	}
	byVersion := make(map[string][]docbank.DocumentSearchOccurrence)
	for _, o := range occurrences {
		byVersion[o.VersionID] = append(byVersion[o.VersionID], o)
	}
	for _, hit := range hits {
		for _, o := range byVersion[hit.ContentVersionID] {
			if len(response.Results) == limit {
				response.Truncated = true
				return nil
			}
			response.Results = append(response.Results, MediaAttachmentResult{MessageID: o.MessageID, ConversationID: o.ConversationID, AttachmentID: o.AttachmentID, Filename: o.Filename, ContainingTitle: o.ContainingTitle, OccurredAt: o.OccurredAt, Excerpt: hit.Excerpt})
		}
	}
	return nil
}

// attachmentSearchError reuses recordings' rejected-query code.
// Other failures keep Docbank's code.
func attachmentSearchError(err error) *apiwire.ErrorResponse {
	_, failure := mediaSearchFailure(err)
	if remote, ok := errors.AsType[*docbankmedia.HTTPError](err); ok {
		switch remote.Reason {
		case "processing_profile_unavailable":
			failure.Error = remote.Reason
		case "processing_consent_required":
			return &apiwire.ErrorResponse{Error: remote.Reason, Message: "Attachment search is unavailable."}
		}
	}
	if failure.Error == "media_search_mode_unavailable" || failure.Error == "processing_profile_unavailable" {
		failure.Message = "Set integrations.docbank.attachment_search_profile to an existing Docbank processing profile with embeddings for semantic attachment search."
		return &failure
	}
	if failure.Error == "invalid_media_search" {
		return &apiwire.ErrorResponse{Error: failure.Error, Message: "Attachment search rejected this query."}
	}
	return &apiwire.ErrorResponse{Error: docbankmedia.ErrorCode(err), Message: "Attachment search is unavailable."}
}
