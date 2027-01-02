package mcp

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"go.kenn.io/kit/textcut"
	"go.kenn.io/msgvault/internal/daemonclient"
	"go.kenn.io/msgvault/internal/deletion"
	"go.kenn.io/msgvault/internal/export"
	"go.kenn.io/msgvault/internal/mcp/contract"
	"go.kenn.io/msgvault/internal/mcp/download"
	"go.kenn.io/msgvault/internal/mcp/messages"
	"go.kenn.io/msgvault/internal/peoplebrowser"
	"go.kenn.io/msgvault/internal/query"
	"go.kenn.io/msgvault/internal/query/readonly"
	"go.kenn.io/msgvault/internal/savedview"
	"go.kenn.io/msgvault/internal/search"
	"go.kenn.io/msgvault/internal/store"
)

type handlers struct {
	messages.Handlers

	toolDiscovery        toolDiscovery
	embeddingStatus      EmbeddingStatusReader
	sensitiveConfirm     bool
	downloads            *download.Cache
	archiveSQLQuerier    ArchiveSQLQuerier
	attachmentsDir       string
	attachmentReader     AttachmentReader
	manifestSaver        DeletionManifestSaver
	stageDeletionLimit   int // Zero uses maxStageDeletionResults.
	dataDir              string
	mediaSearcher        MediaSearcher
	peopleBackend        peoplebrowser.Backend
	directoryBackend     peoplebrowser.DirectoryLister
	semanticPeople       peoplebrowser.SemanticPeopleSearcher
	organizationBackend  peoplebrowser.OrganizationLister
	savedViews           savedview.Service
	meetings             MeetingBackend
	calendar             CalendarBackend
	calEvents            CalendarEventsBackend
	timelineBackend      TimelineBackend
	personAgendaBackend  PersonAgendaBackend
	personCards          PersonCardsBackend
	personTierBackend    PersonTierBackend
	kata                 KataBackend
	identityReview       IdentityReviewBackend
	personCardDAV        PersonCardDAVBackend
	messageTags          MessageTagBackend
	personCreator        PersonCreator
	messageArchive       MessageArchiveBackend
	identityScoring      IdentityScoringBackend
	drafts               DraftRunner
	contactRoutesBackend ContactRoutesBackend
	chatDiscoveryBackend ChatDiscoveryBackend
	emailFamilyBackend   EmailFamilyBackend
	deliveryPolicies     DeliveryPolicyBackend
	// deletionSelections is set only when the daemon supports selection staging.
	deletionSelections OperationBackend
}

// ArchiveSQLQuerier executes SQL confined to published archive analytics data.
type ArchiveSQLQuerier interface {
	QueryArchiveSQL(ctx context.Context, sql string, fresh bool) (*query.QueryResult, *daemonclient.CacheBuildAccepted, error)
}

func (h *handlers) querySQL(ctx context.Context, req contract.Request) (*contract.Result, error) {
	args := req.GetArguments()
	sql, ok := args["sql"].(string)
	if !ok || strings.TrimSpace(sql) == "" {
		return contract.ErrorResult("sql is required"), nil
	}
	if err := readonly.EnsureReadOnly(sql); err != nil {
		return contract.ErrorResult(err.Error()), nil
	}
	fresh, _ := args["fresh"].(bool)
	if h.archiveSQLQuerier == nil {
		return contract.ErrorResult("SQL queries are unavailable"), nil
	}
	result, accepted, err := h.archiveSQLQuerier.QueryArchiveSQL(ctx, sql, fresh)
	if err != nil {
		return nil, contract.NewInternalError("query SQL", err)
	}
	if accepted != nil {
		return contract.JSONResult(accepted)
	}
	return contract.JSONResult(result)
}

// AttachmentReader fetches content-addressed attachment bytes. It is optional:
// local MCP servers can read from attachmentsDir, while daemon-routed MCP
// servers can fetch the bytes over HTTP.
type AttachmentReader interface {
	ReadAttachment(ctx context.Context, contentHash string) ([]byte, error)
}

// DeletionManifestSaver persists staged deletion manifests. It is optional:
// direct/local MCP servers can save under dataDir, while daemon-routed MCP
// servers save through the selected daemon.
type DeletionManifestSaver interface {
	SaveManifest(ctx context.Context, manifest *deletion.Manifest) error
}

const maxAttachmentSize = 50 * 1024 * 1024 // 50MB

type attachmentExportFile interface {
	Write(data []byte) (int, error)
	Close() error
}

var markUntrusted = export.MarkUntrusted

var createAttachmentExportFile = func(path string, mode os.FileMode) (attachmentExportFile, string, error) {
	return export.CreateExclusiveFile(path, mode)
}

func (h *handlers) getAttachment(ctx context.Context, req contract.Request) (*contract.Result, error) {
	args := req.GetArguments()

	id, err := contract.GetIDArg(args, contract.ArgAttachmentID)
	if err != nil {
		return contract.ErrorResult(err.Error()), nil
	}
	chunkReq, chunked, err := download.ParseArgs(args)
	if err != nil {
		return contract.ErrorResult(err.Error()), nil
	}

	var payload *download.Attachment
	var snapshot *download.Snapshot
	if chunked {
		snapshot, err = h.downloads.Get(ctx, download.Key{Attachment: id}, chunkReq, func() (*download.Snapshot, error) {
			payload, err := h.attachmentService().loadBounded(ctx, id, download.MaxBytes)
			if err != nil {
				return nil, err
			}
			snapshot := &download.Snapshot{Data: payload.Data, Attachment: payload}
			snapshot.Validate = func(ctx context.Context) error {
				current, err := h.Engine.GetAttachment(ctx, id)
				if err != nil {
					return contract.NewInternalError("authorize attachment chunk", err)
				}
				if current == nil || !store.AttachmentContentHashesEqual(current.ContentHash, payload.Metadata.ContentHash) {
					return download.ErrExpired
				}
				return nil
			}
			return snapshot, nil
		})
		if err == nil {
			payload = snapshot.Attachment
		}
	} else {
		payload, err = h.attachmentService().load(ctx, id)
	}
	if err != nil {
		if unavailable, ok := errors.AsType[*attachmentUnavailableError](err); ok {
			return contract.ErrorResult(unavailable.message), nil
		}
		if errors.Is(err, download.ErrExpired) || errors.Is(err, download.ErrTooLarge) {
			return contract.ErrorResult(err.Error()), nil
		}
		return nil, err
	}
	att := payload.Metadata
	metaObj := getAttachmentResponse{
		Docbank:  att.Docbank,
		Filename: att.Filename,
		MIMEType: payload.MIMEType,
		Size:     att.Size,
	}
	if chunked {
		chunk, err := download.Slice(snapshot.Data, snapshot.Digest, chunkReq)
		if err != nil {
			return contract.ErrorResult(err.Error()), nil
		}
		metaObj.Size = chunk.Size
		metaObj.Offset, metaObj.Length = &chunk.Offset, &chunk.Length
		metaObj.SHA256, metaObj.Complete, metaObj.DataBase64 = &chunk.SHA256, &chunk.Complete, &chunk.DataBase64
		return contract.JSONResult(metaObj)
	}
	result, err := contract.JSONResult(metaObj)
	if err != nil {
		return nil, err
	}
	result.EmbeddedResource = &contract.EmbeddedResource{
		URI:      attachmentResourceURI(att.ID),
		MIMEType: payload.MIMEType,
		Blob:     base64.StdEncoding.EncodeToString(payload.Data),
	}
	return result, nil
}

func (h *handlers) exportAttachment(ctx context.Context, req contract.Request) (*contract.Result, error) {
	args := req.GetArguments()

	id, err := contract.GetIDArg(args, contract.ArgAttachmentID)
	if err != nil {
		return contract.ErrorResult(err.Error()), nil
	}

	payload, err := h.attachmentService().load(ctx, id)
	if err != nil {
		if unavailable, ok := errors.AsType[*attachmentUnavailableError](err); ok {
			return contract.ErrorResult(unavailable.message), nil
		}
		return nil, err
	}
	att := payload.Metadata
	data := payload.Data

	// Determine destination directory.
	destDir, _ := args[contract.ArgDestination].(string)
	if destDir == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return nil, contract.NewInternalError("resolve export home directory", err)
		}
		destDir = filepath.Join(home, "Downloads")
	}

	info, err := os.Stat(destDir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return contract.ErrorResult("destination directory does not exist: " + destDir), nil
		}
		return nil, contract.NewInternalError("inspect attachment export destination", err)
	}
	if !info.IsDir() {
		return contract.ErrorResult("destination directory does not exist: " + destDir), nil
	}

	// Sanitize and deduplicate filename.
	filename := export.AttachmentFilename(att.Filename, att.ContentHash)
	f, outPath, err := createAttachmentExportFile(filepath.Join(destDir, filename), 0600)
	if err != nil {
		return nil, contract.NewInternalError("create attachment export", err)
	}
	_, writeErr := f.Write(data)
	closeErr := f.Close()
	if writeErr != nil {
		_ = os.Remove(outPath)
		return nil, contract.NewInternalError("write attachment export", writeErr)
	}
	if closeErr != nil {
		_ = os.Remove(outPath)
		return nil, contract.NewInternalError("close attachment export", closeErr)
	}
	resp := exportAttachmentResponse{
		Path:     outPath,
		Filename: filepath.Base(outPath),
		Size:     int64(len(data)),
	}
	if err := markUntrusted(outPath); err != nil {
		resp.Warning = export.UnmarkedWarning(resp.Filename, err)
	}
	return contract.JSONResult(resp)
}

// maxStageDeletionResults limits how many messages can be staged in one call.
const maxStageDeletionResults = query.MaxDeletionTargetSearchResults - 1

func (h *handlers) stageDeletion(ctx context.Context, req contract.Request) (*contract.Result, error) {
	args := req.GetArguments()
	if _, ok := args["selection"]; ok {
		return h.stageDeletionSelection(ctx, req)
	}

	limit := h.stageDeletionLimit
	if limit == 0 {
		limit = maxStageDeletionResults
	}

	// Look up account filter
	account, _ := args[contract.ArgAccount].(string)
	selection, err := h.ResolveReadSelection(ctx, account, args)
	if err != nil {
		return messages.DependencyError("resolve deletion account", err)
	}
	sourceID := selection.SourceID

	// Check for query vs structured filters
	queryStr, _ := args[contract.ArgQuery].(string)
	queryStr = strings.TrimSpace(queryStr)
	hasQuery := queryStr != ""

	// Check for any structured filter
	fromStr, _ := args[contract.ArgFrom].(string)
	domainStr, _ := args["domain"].(string)
	labelStr, _ := args["label"].(string)
	hasAttachment, _ := args["has_attachment"].(bool)
	afterDate, err := contract.GetDateArg(args, contract.ArgAfter)
	if err != nil {
		return contract.ErrorResult(err.Error()), nil
	}
	beforeDate, err := contract.GetDateArg(args, contract.ArgBefore)
	if err != nil {
		return contract.ErrorResult(err.Error()), nil
	}

	hasStructuredFilter := fromStr != "" || domainStr != "" || labelStr != "" ||
		hasAttachment || afterDate != nil || beforeDate != nil

	// Validate: must have either query or structured filters, but not both
	if hasQuery && hasStructuredFilter {
		return contract.ErrorResult("use either 'query' or structured filters (from, domain, label, etc.), not both"), nil
	}
	if !hasQuery && !hasStructuredFilter {
		return contract.ErrorResult("must provide either 'query' or at least one filter (from, domain, label, after, before, has_attachment)"), nil
	}

	var targets []query.DeletionTarget
	var description string
	var searchNote string
	var skipped int

	if hasQuery {
		// Query-based search
		q := search.ParseORInLocation(queryStr, h.SearchLocation)
		if err := q.Err(); err != nil {
			return contract.ErrorResult(err.Error()), nil
		}
		if q.IsEmpty() {
			return contract.ErrorResult("query must contain at least one search term or filter"), nil
		}
		// Query scopes survive FTS fallback; SourceID also crosses the daemon boundary.
		if err := selection.ApplyToQuery(q); err != nil {
			return contract.ErrorResult(err.Error()), nil
		}
		mode := query.DeletionSearchFast
		if q.HasOR() && q.HasTextTerms() {
			mode = query.DeletionSearchDeep
			searchNote = "Full-text OR search includes body matches. "
		}
		resolver, ok := h.Engine.(query.BoundedDeletionTargetSearchResolver)
		if !ok {
			return messages.DependencyError("search messages for deletion", errors.New("query engine requires bounded deletion search support"))
		}
		filter := query.MessageFilter{SourceID: sourceID}
		var matched int
		targets, matched, err = resolver.GetDeletionTargetsBySearchBounded(ctx, q, filter, mode, limit+1)
		if err == nil && mode == query.DeletionSearchFast && matched == 0 && q.HasTextTerms() {
			targets, matched, err = resolver.GetDeletionTargetsBySearchBounded(ctx, q, filter, query.DeletionSearchDeep, limit+1)
		}
		if err != nil {
			return messages.DependencyError("search messages for deletion", err)
		}
		if matched > limit {
			return contract.ErrorResult(fmt.Sprintf("more than %d Gmail, Microsoft Graph, or IMAP messages match; stage_deletion stages at most %d per call. Narrow the selection with before:/after:, account, or source_id and stage each part", limit, limit)), nil
		}
		if matched > 0 && len(targets) == 0 {
			return contract.ErrorResult(fmt.Sprintf("%d messages match, but none can be deleted from their source", matched)), nil
		}
		skipped = matched - len(targets)
		description = "query: " + queryStr
		description = textcut.PrefixBytes(description, 50)
	} else {
		// Structured filter
		filter := query.MessageFilter{
			SourceID:            sourceID,
			Sender:              fromStr,
			Domain:              domainStr,
			Label:               labelStr,
			WithAttachmentsOnly: hasAttachment,
			After:               afterDate,
			Before:              beforeDate,
			Pagination: query.Pagination{
				Limit: limit + 1,
			},
		}
		selection.ApplyToFilter(&filter)

		var err error
		targets, err = h.Engine.GetDeletionTargetsByFilter(ctx, filter)
		if err != nil {
			return nil, contract.NewInternalError("filter messages for deletion", err)
		}

		if len(targets) > limit {
			return contract.ErrorResult(fmt.Sprintf("more than %d messages match; stage_deletion stages at most %d per call. Narrow the selection with before:/after:, account, or source_id and stage each part", limit, limit)), nil
		}

		// Build description from filters
		var parts []string
		if fromStr != "" {
			parts = append(parts, "from:"+fromStr)
		}
		if domainStr != "" {
			parts = append(parts, "domain:"+domainStr)
		}
		if labelStr != "" {
			parts = append(parts, "label:"+labelStr)
		}
		if hasAttachment {
			parts = append(parts, "has:attachment")
		}
		if afterDate != nil {
			parts = append(parts, "after:"+afterDate.Format("2006-01-02"))
		}
		if beforeDate != nil {
			parts = append(parts, "before:"+beforeDate.Format("2006-01-02"))
		}
		description = "filter: " + strings.Join(parts, " ")
		description = textcut.PrefixBytes(description, 50)
	}

	if len(targets) == 0 {
		return contract.ErrorResult("no deletable messages match the specified criteria"), nil
	}
	source, sourceErr := deletion.SourceReferenceForTargets(targets)
	if errors.Is(sourceErr, deletion.ErrMultipleDeletionSources) {
		return contract.ErrorResult("selected messages span multiple sources; set account or stage each source separately"), nil
	}
	if errors.Is(sourceErr, deletion.ErrIncompleteDeletionSource) {
		return contract.ErrorResult("selected message has incomplete source metadata"), nil
	}
	if sourceErr != nil {
		return contract.ErrorResult(sourceErr.Error()), nil
	}
	gmailIDs := deletion.SourceMessageIDs(targets)

	manifest := deletion.NewManifestForSource(description, gmailIDs, source)
	manifest.CreatedBy = "mcp"

	// Set filter metadata for execution
	manifest.Filters.Account = source.Identifier
	if fromStr != "" {
		manifest.Filters.Senders = []string{fromStr}
	}
	if domainStr != "" {
		manifest.Filters.SenderDomains = []string{domainStr}
	}
	if labelStr != "" {
		manifest.Filters.Labels = []string{labelStr}
	}
	if afterDate != nil {
		manifest.Filters.After = afterDate.Format("2006-01-02")
	}
	if beforeDate != nil {
		manifest.Filters.Before = beforeDate.Format("2006-01-02")
	}

	if err := h.saveDeletionManifest(ctx, manifest); err != nil {
		return messages.DependencyError("save deletion manifest", err)
	}

	return contract.JSONResult(stageDeletionResponse{
		BatchID:      manifest.ID,
		SkippedCount: skipped,
		MessageCount: len(gmailIDs),
		Status:       string(manifest.Status),
		NextStep:     deletionNextStep(manifest.ID, skipped, len(targets), searchNote),
	})
}

func deletionNextStep(id string, skipped, staged int, searchNote string) string {
	// Name the batch so execution cannot pick up another pending batch.
	next := searchNote + "In the invoking CLI's config.toml, set '[deletion] remote_enabled = true' for durable consent and run 'msgvault deletion execute " + id + "'; for one command instead, run 'MSGVAULT_ENABLE_REMOTE_DELETE=1 msgvault deletion execute " + id + "'. Run 'msgvault deletion cancel " + id + "' to cancel"
	if skipped > 0 {
		next = fmt.Sprintf("%d of %d matching item(s) were skipped because they are no longer in the archive or cannot be deleted from their source. ", skipped, skipped+staged) + next
	}
	return next
}

func (h *handlers) saveDeletionManifest(ctx context.Context, manifest *deletion.Manifest) error {
	if h.manifestSaver != nil {
		return h.manifestSaver.SaveManifest(ctx, manifest)
	}
	deletionsDir := filepath.Join(h.dataDir, "deletions")
	manager, err := deletion.NewManager(deletionsDir)
	if err != nil {
		return fmt.Errorf("create deletion manager: %w", err)
	}
	return manager.SaveManifest(manifest)
}
