package api

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"go.kenn.io/msgvault/internal/docbankmedia"
	"go.kenn.io/msgvault/internal/mediasubmit"
	"go.kenn.io/msgvault/internal/personscope"
	"go.kenn.io/msgvault/internal/personscope/resolver"
	"go.kenn.io/msgvault/internal/store"
)

type MediaSearchResult struct {
	Filename        string     `json:"filename,omitempty"`
	ContainingTitle string     `json:"containing_title,omitempty"`
	OccurredAt      *time.Time `json:"occurred_at,omitempty"`
	MessageID       int64      `json:"message_id"`
	ConversationID  int64      `json:"conversation_id"`
	AttachmentID    int64      `json:"attachment_id"`
	Origin          string     `json:"origin" enum:"supplied,generated"`
	Excerpt         string     `json:"excerpt" doc:"Plain text excerpt without search highlight markers"`
	StartMS         *int64     `json:"start_ms,omitempty"`
	EndMS           *int64     `json:"end_ms,omitempty"`
}

type MediaSearchStatusResponse struct {
	Configured bool `json:"configured"`
}

func (s *Server) handleMediaSearchStatus(w http.ResponseWriter, r *http.Request) {
	reader := s.messageRecordings
	writeJSON(w, http.StatusOK, MediaSearchStatusResponse{Configured: reader != nil && reader.Client != nil})
}

type MediaSearchResponse struct {
	ActualMode             string                      `json:"actual_mode" doc:"Recording mode Docbank ran: lexical, semantic, hybrid, or unavailable when no recording search ran"`
	Degradations           []string                    `json:"degradations" doc:"Why recording search ran below the requested mode, such as semantic_unconfigured or semantic_unavailable"`
	Attachments            *MediaAttachmentSearch      `json:"attachments,omitempty"`
	RecordingsError        *ErrorResponse              `json:"recordings_error,omitempty"`
	Coverage               docbankmedia.SearchCoverage `json:"coverage"`
	PendingOccurrences     int                         `json:"pending_occurrences"`
	UnavailableOccurrences int                         `json:"unavailable_occurrences"`
	AttributionUnavailable int                         `json:"attribution_unavailable" doc:"Current recording occurrences whose selected transcript cannot be attributed, including searches with no hits"`
	Partial                bool                        `json:"partial" doc:"Coverage or occurrence attribution is incomplete, even with no matching excerpts"`
	Truncated              bool                        `json:"truncated"`
	Results                []MediaSearchResult         `json:"results"`
}

// participantClusterExpander is implemented by analytics engines that expand
// Explore participant filters through committed identity clusters.
type participantClusterExpander interface {
	ExpandParticipantClusterMembers(ctx context.Context, ids []int64) ([]int64, error)
}

func (s *Server) expandParticipantGroup(ctx context.Context, st ClusterLookupStore, ids []int64) ([]int64, error) {
	if clusters, ok := s.queryEngineForContext(ctx).(participantClusterExpander); ok {
		return clusters.ExpandParticipantClusterMembers(ctx, ids)
	}
	if st == nil {
		return ids, nil
	}
	var members []int64
	for _, id := range ids {
		linked, err := st.ClusterMembers(id)
		if err != nil {
			return nil, err
		}
		members = append(members, linked...)
	}
	slices.Sort(members)
	return slices.Compact(members), nil
}

// participantScope selects participantID's identity cluster with the
// membership Explore's Person filter matches unless directions narrow it.
// Engines without committed clusters fall back to the archive's current links.
func (s *Server) participantScope(
	ctx context.Context, st *store.Store, participantID int64, directions []personscope.Direction,
) (*personscope.Scope, error) {
	members, err := s.expandParticipantGroup(ctx, st, []int64{participantID})
	if err != nil {
		return nil, fmt.Errorf("expand participant %d identity cluster: %w", participantID, err)
	}
	normalized, membership, err := resolver.NormalizeDirections(directions)
	if err != nil {
		return nil, err
	}
	return &personscope.Scope{ParticipantIDs: members, Directions: normalized, ParticipantMembership: membership}, nil
}

func (s *Server) handleMediaSearch(w http.ResponseWriter, r *http.Request) {
	q := strings.TrimSpace(r.URL.Query().Get("q"))
	mode := r.URL.Query().Get("mode")
	limit, found, err := queryInt(r, "limit")
	if !found {
		limit = 20
	}
	personID, _, personErr := queryInt64(r, "person_id")
	participantID, _, participantErr := queryInt64(r, "participant_id")
	directions := make([]personscope.Direction, 0)
	for _, value := range r.URL.Query()["direction"] {
		for direction := range strings.SplitSeq(value, ",") {
			directions = append(directions, personscope.Direction(direction))
		}
	}
	invalidQuery := q == "" || len(q) > 8192 || limit < 1 || limit > 100
	invalidPerson := personID < 0 || (r.URL.Query().Has("person_id") && personID == 0)
	invalidParticipant := participantID < 0 || (r.URL.Query().Has("participant_id") && participantID == 0)
	unscopedDirections := len(directions) > 0 && personID == 0 && participantID == 0
	if err != nil || personErr != nil || participantErr != nil || invalidQuery || invalidPerson || invalidParticipant || unscopedDirections {
		s.rejectBadParam(w, errors.New("q is required and must be at most 8192 bytes, limit must be 1 to 100, and directions require a positive person_id or participant_id"))
		return
	}
	if personID > 0 && participantID > 0 {
		s.rejectBadParam(w, errors.New("person_id and participant_id are mutually exclusive"))
		return
	}
	if _, _, err := resolver.NormalizeDirections(directions); err != nil {
		s.rejectBadParam(w, errors.New("direction must be from_person, to_person, or group"))
		return
	}
	if mode == "" {
		mode = mediaSearchModeLexical
	}
	if mode != mediaSearchModeLexical && mode != "semantic" && mode != "hybrid" {
		s.rejectBadParam(w, errors.New("mode must be lexical, semantic, or hybrid"))
		return
	}
	reader := s.messageRecordings
	if reader == nil || reader.Client == nil {
		writeError(w, http.StatusServiceUnavailable, "media_search_unavailable", "Configure Docbank to search transcripts and attachment text")
		return
	}
	reference := resolver.Reference{Kind: resolver.ReferencePerson, ID: personID}
	if participantID > 0 {
		reference = resolver.Reference{Kind: resolver.ReferenceParticipant, ID: participantID}
	}
	resolve := func() (*personscope.Scope, error) {
		if reference.ID == 0 {
			return nil, nil //nolint:nilnil // No person scope searches the full visible archive.
		}
		if participantID > 0 {
			return s.participantScope(r.Context(), reader.Store, participantID, directions)
		}
		resolution, err := resolver.Resolve(r.Context(), reader.Store, reference, directions)
		return &resolution.Scope, err
	}
	scope, err := resolve()
	if err != nil {
		s.writePersonScopeError(w, reference, err, "media")
		return
	}
	var response MediaSearchResponse
	var attachments MediaAttachmentSearch
	var attachmentErr error
	var searches sync.WaitGroup
	searches.Go(func() {
		response, err = reader.search(r.Context(), nil, q, mode, limit, scope, resolve)
	})
	if s.docbankAttachments != nil {
		searches.Go(func() {
			attachments, attachmentErr = s.docbankAttachments.SearchAttachments(r.Context(), nil, q, mode, limit, scope, resolve)
		})
	}
	searches.Wait()
	if scopeErr, ok := errors.AsType[*mediaSearchScopeError](err); ok {
		s.writePersonScopeError(w, reference, scopeErr.err, "media")
		return
	}
	if scopeErr, ok := errors.AsType[*mediaSearchScopeError](attachmentErr); ok {
		s.writePersonScopeError(w, reference, scopeErr.err, "media")
		return
	}
	if s.docbankAttachments != nil {
		response.Attachments = &attachments
		if attachments.Error != nil {
			s.logger.Warn("search mirrored attachments", "code", attachments.Error.Error)
		}
	}
	if s.writeIfContextError(w, r.Context().Err()) {
		return
	}
	// When both nonlexical searches fail, the attachment error carries the more
	// specific profile or consent guidance. A recording success keeps its hits.
	if mode != mediaSearchModeLexical && attachmentErr != nil && err != nil {
		if s.writeIfContextError(w, attachmentErr) {
			return
		}
		status, _ := mediaSearchFailure(attachmentErr)
		writeError(w, status, attachments.Error.Error, attachments.Error.Message)
		return
	}
	if err != nil {
		status, failure := mediaSearchFailure(err)
		if failure.Error == "invalid_media_search" || response.Attachments == nil || response.Attachments.Error != nil {
			if s.writeIfContextError(w, err) {
				return
			}
			s.logger.Warn("search media transcripts", "code", docbankmedia.ErrorCode(err))
			writeError(w, status, failure.Error, failure.Message)
			return
		}
		response = MediaSearchResponse{
			ActualMode:      "unavailable",
			Degradations:    []string{},
			Attachments:     response.Attachments,
			RecordingsError: &failure,
			Results:         []MediaSearchResult{},
			Coverage:        docbankmedia.SearchCoverage{State: "unknown"},
			Partial:         true,
		}
		if !errors.Is(err, errMediaSearchMode) {
			s.logger.Warn("search media transcripts", "code", docbankmedia.ErrorCode(err))
		}
	}

	writeJSON(w, http.StatusOK, response)
}

func mediaSearchFailure(err error) (int, ErrorResponse) {
	httpErr, httpError := errors.AsType[*docbankmedia.HTTPError](err)
	switch {
	case errors.Is(err, errMediaSearchMode):
		return http.StatusServiceUnavailable, ErrorResponse{Error: "media_search_mode_unavailable", Message: "Set integrations.docbank.recording_search_profile to a Docbank transcript profile with embeddings for semantic recording search."}
	case errors.Is(err, errMediaSearchScope):
		return http.StatusBadRequest, ErrorResponse{Error: "media_search_scope_limit", Message: "Search supports at most 4096 media versions and source selectors; add a Person filter in the browser, set --person in the CLI, or person_id or participant_id in the API to narrow the scope"}
	case httpError && httpErr.Status == http.StatusBadRequest:
		return http.StatusBadRequest, ErrorResponse{Error: "invalid_media_search", Message: "Docbank rejected the search query"}
	default:
		return http.StatusServiceUnavailable, ErrorResponse{Error: "media_search_unavailable", Message: "Docbank transcript search is unavailable"}
	}
}

const mediaSearchModeLexical = "lexical"

var errMediaSearchMode = errors.New("media search mode unavailable")

// searchProfile picks the Docbank profile and mode for a media search.
// Without a configured profile, hybrid falls back to lexical and semantic fails.
func searchProfile(mode, configured string) (profile, actual string, err error) {
	switch {
	case mode == mediaSearchModeLexical:
		// Lexical spans profiles but still requires a registered profile name.
		return suppliedTranscriptProfile, mode, nil
	case configured != "":
		return configured, mode, nil
	case mode == "semantic":
		return "", "", errMediaSearchMode
	default:
		return suppliedTranscriptProfile, mediaSearchModeLexical, nil
	}
}

var errMediaSearchScope = errors.New("media search scope exceeds the supported fence")

type mediaSearchScopeError struct{ err error }

func (e *mediaSearchScopeError) Error() string { return e.err.Error() }
func (e *mediaSearchScopeError) Unwrap() error { return e.err }

func searchEligible(o store.MessageMediaOccurrence, origin string, revisions map[int64]string) bool {
	return o.RetentionState == store.BeeperMediaRetentionRetained && o.VaultUID != "" && o.DocbankSourceID != "" &&
		o.SourceVersionID != "" && o.ContentVersionID != "" && transcriptRevisionMatches(o, origin, revisions[o.AttachmentID])
}

func (reader *MessageRecordingReader) searchRevisions(ctx context.Context, occurrences []store.MessageMediaOccurrence) (map[int64]string, error) {
	ids := make([]int64, 0, len(occurrences))
	seen := make(map[int64]bool)
	for _, o := range occurrences {
		if !seen[o.AttachmentID] {
			seen[o.AttachmentID] = true
			ids = append(ids, o.AttachmentID)
		}
	}
	return mediasubmit.MediaRevisions(ctx, reader.Store, ids)
}

func mediaSearchSource(o store.MessageMediaOccurrence) docbankmedia.SearchMediaSource {
	return docbankmedia.SearchMediaSource{SourceID: o.DocbankSourceID, SourceVersionID: o.SourceVersionID, ContentVersionID: o.ContentVersionID}
}

func (reader *MessageRecordingReader) search(ctx, remoteCtx context.Context, query, mode string, limit int, scope *personscope.Scope, resolve func() (*personscope.Scope, error)) (MediaSearchResponse, error) {
	response := MediaSearchResponse{ActualMode: "unavailable", Degradations: []string{}, Results: []MediaSearchResult{}, Coverage: docbankmedia.SearchCoverage{State: "unknown"}}
	profile, actual, err := searchProfile(mode, reader.SearchProfile)
	if err != nil {
		return response, err
	}
	if actual != mode {
		response.Partial = true
		response.Degradations = append(response.Degradations, "semantic_unconfigured")
	}
	occurrences, err := reader.Store.ListMediaSearchOccurrences(ctx, reader.Destination, scope)
	if err != nil {
		return response, err
	}
	selectors := []docbankmedia.SearchMediaSelector{}
	selectorIndex := make(map[docbankmedia.SearchMediaSource]int)
	fence := docbankmedia.SearchFence{}
	for _, o := range occurrences {
		if !searchEligible(o, "generated", nil) {
			continue
		}
		fence.VaultUID = o.VaultUID
		source := mediaSearchSource(o)
		if _, exists := selectorIndex[source]; !exists {
			selectorIndex[source] = len(selectors)
			selectors = append(selectors, docbankmedia.SearchMediaSelector{SearchMediaSource: source, SuppliedInputIDs: []string{}})
		}
	}
	if len(selectors) > docbankmedia.MaxSearchVersions {
		return response, errMediaSearchScope
	}
	supplied := []store.MessageMediaOccurrence{}
	for _, o := range occurrences {
		if searchEligible(o, "generated", nil) && o.SuppliedInputID != "" {
			supplied = append(supplied, o)
		}
	}
	revisions, err := reader.searchRevisions(ctx, supplied)
	if err != nil {
		return response, err
	}
	oversized := make(map[docbankmedia.SearchMediaSource]bool)
	for _, o := range supplied {
		if transcriptRevisionMatches(o, "supplied", revisions[o.AttachmentID]) {
			selector := &selectors[selectorIndex[mediaSearchSource(o)]]
			if !slices.Contains(selector.SuppliedInputIDs, o.SuppliedInputID) {
				if len(selector.SuppliedInputIDs) == docbankmedia.MaxSearchSuppliedInputs {
					oversized[selector.SearchMediaSource] = true
					continue
				}
				selector.SuppliedInputIDs = append(selector.SuppliedInputIDs, o.SuppliedInputID)
			}
		}
	}
	selectors = slices.DeleteFunc(selectors, func(selector docbankmedia.SearchMediaSelector) bool {
		return oversized[selector.SearchMediaSource]
	})
	versions := make(map[string]bool)
	for _, selector := range selectors {
		if !versions[selector.ContentVersionID] {
			versions[selector.ContentVersionID] = true
			fence.ContentVersionIDs = append(fence.ContentVersionIDs, selector.ContentVersionID)
		}
	}
	request := docbankmedia.SearchRequest{Query: query, Mode: mediaSearchModeLexical, Limit: docbankmedia.MaxSearchResults, Profile: suppliedTranscriptProfile, ContentFirst: true}
	var report docbankmedia.SearchReport
	callCtx, cancel := docbankCallContext(ctx, remoteCtx)
	defer cancel()
	if len(fence.ContentVersionIDs) == 0 {
		// Validate the query lexically so an empty scope sends nothing to an encoder.
		if err := reader.Client.ValidateSearch(callCtx, request); err != nil {
			return response, err
		}
		response.Coverage.State = "complete"
		response.Partial = response.Partial || mode != mediaSearchModeLexical
	} else {
		request.Mode, request.Profile = actual, profile
		request.Fence, request.MediaSources = &fence, selectors
		report, err = reader.Client.Search(callCtx, request)
		if err != nil {
			return response, err
		}
		response.ActualMode, response.Coverage, response.Truncated = report.ActualMode, report.Coverage, report.Truncated
		response.Degradations = append(response.Degradations, report.Degradations...)
		response.Partial = response.Partial || report.Coverage.State != "complete" || report.ActualMode != mode || len(response.Degradations) > 0
	}
	// Resolve again so an identity change during remote work cannot broaden presentation.
	scope, err = resolve()
	if err != nil {
		return response, &mediaSearchScopeError{err}
	}
	current, err := reader.Store.ListMediaSearchOccurrences(ctx, reader.Destination, scope)
	if err != nil {
		return response, err
	}
	selections := make(map[docbankmedia.SearchMediaSource]docbankmedia.SearchMediaSelection, len(report.MediaSelections))
	for _, selection := range report.MediaSelections {
		selections[selection.SearchMediaSource] = selection
		response.Partial = response.Partial || selection.Completeness != "complete"
	}
	supplied = supplied[:0]
	fresh := make(map[string]store.MessageMediaOccurrence, len(current))
	for _, o := range current {
		fresh[o.OccurrenceRef] = o
		if oversized[mediaSearchSource(o)] {
			continue
		}
		if selection, found := selections[mediaSearchSource(o)]; o.SuppliedInputID != "" && (!found || selection.Origin == "supplied") {
			supplied = append(supplied, o)
		}
	}
	revisions, err = reader.searchRevisions(ctx, supplied)
	if err != nil {
		return response, err
	}
	before := make(map[string]store.MessageMediaOccurrence, len(occurrences))
	for _, o := range occurrences {
		before[o.OccurrenceRef] = o
		if _, exists := fresh[o.OccurrenceRef]; !exists {
			response.Partial = true
		}
	}
	response.UnavailableOccurrences, err = reader.Store.MediaSearchLocalGaps(ctx, reader.Destination, scope)
	if err != nil {
		return response, err
	}
	currentSources := make(map[docbankmedia.SearchMediaSource][]store.MessageMediaOccurrence)
	for _, o := range current {
		previous, exists := before[o.OccurrenceRef]
		source := mediaSearchSource(o)
		stable := exists && o.MessageID == previous.MessageID && o.ConversationID == previous.ConversationID && o.AttachmentID == previous.AttachmentID &&
			o.VaultUID == previous.VaultUID && source == mediaSearchSource(previous)
		response.Partial = response.Partial || !stable
		selection, selected := selections[source]
		if !selected {
			currentRevision := o.SuppliedInputID == "" || transcriptRevisionMatches(o, "supplied", revisions[o.AttachmentID])
			if !oversized[source] && currentRevision && reader.UploadConsent && (o.RetentionState == store.BeeperMediaRetentionPending || o.RetentionState == store.BeeperMediaRetentionSourceUnavailable ||
				o.DeliveryPhase == "pending-artifact" || o.DeliveryPhase == "pending-process" || o.DeliveryPhase == "observing") {
				response.PendingOccurrences++
			} else {
				response.UnavailableOccurrences++
			}
			continue
		}
		if !stable || !searchEligible(o, selection.Origin, revisions) ||
			(selection.Origin == "supplied" && (o.Revision != previous.Revision || !suppliedTranscriptMatches(o, selection.SuppliedInputID))) {
			response.AttributionUnavailable++
			response.Partial = true
			continue
		}
		currentSources[source] = append(currentSources[source], o)
	}
	response.Partial = response.Partial || response.PendingOccurrences+response.UnavailableOccurrences > 0
	for _, hit := range report.Results {
		evidence := hit.Evidence[0]
		for _, source := range evidence.MediaSources {
			for _, o := range currentSources[source] {
				if len(response.Results) == limit {
					response.Truncated = true
					return response, nil
				}
				result := MediaSearchResult{MessageID: o.MessageID, ConversationID: o.ConversationID, AttachmentID: o.AttachmentID, Origin: selections[source].Origin, Excerpt: hit.Excerpt,
					Filename: o.Filename, ContainingTitle: o.ContainingTitle, OccurredAt: o.OccurredAt}
				if evidence.TimeSpan != nil {
					result.StartMS, result.EndMS = &evidence.TimeSpan.StartMS, &evidence.TimeSpan.EndMS
				}
				response.Results = append(response.Results, result)
			}
		}
	}
	return response, nil
}
